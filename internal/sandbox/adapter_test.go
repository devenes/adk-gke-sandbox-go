package sandbox_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

type mockClaimedSandbox struct {
	claimName   string
	sandboxName string
	writeErr    error
	runResult   *k8ssandbox.ExecutionResult
	runErr      error
	closeErr    error
	closed      bool
}

func (m *mockClaimedSandbox) ClaimName() string   { return m.claimName }
func (m *mockClaimedSandbox) SandboxName() string { return m.sandboxName }

func (m *mockClaimedSandbox) Write(_ context.Context, _ string, _ []byte, _ ...k8ssandbox.CallOption) error {
	return m.writeErr
}

func (m *mockClaimedSandbox) Run(_ context.Context, _ string, _ ...k8ssandbox.CallOption) (*k8ssandbox.ExecutionResult, error) {
	if m.runErr != nil {
		return nil, m.runErr
	}
	return m.runResult, nil
}

func (m *mockClaimedSandbox) Close(_ context.Context) error {
	m.closed = true
	return m.closeErr
}

func TestAdapterEndToEndWithRuntimeServer(t *testing.T) {
	rtCfg := runtime.DefaultConfig()
	rtCfg.WorkspaceDir = t.TempDir()
	rtSrv, err := runtime.NewServer(rtCfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(rtSrv.Handler())
	defer ts.Close()

	factory := sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client())
	adapter, err := sandbox.NewAdapter(factory, 5*time.Second, nil, nil)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	t.Run("successful execution", func(t *testing.T) {
		res, execErr := adapter.Execute(context.Background(), execution.Request{
			Source:  "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"from adapter\") }\n",
			Timeout: 10 * time.Second,
		})
		if execErr != nil {
			t.Fatalf("Execute error: %v", execErr)
		}
		if res.ExitCode != 0 {
			t.Fatalf("ExitCode = %d, stderr = %s", res.ExitCode, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) != "from adapter" {
			t.Fatalf("Stdout = %q, want %q", res.Stdout, "from adapter\n")
		}
		if res.Stage != execution.StageRun {
			t.Fatalf("Stage = %q, want %q", res.Stage, execution.StageRun)
		}
	})

	t.Run("compilation failure sets StageCompilation", func(t *testing.T) {
		res, execErr := adapter.Execute(context.Background(), execution.Request{
			Source:  "package main\nfunc main() { doesNotCompile() }\n",
			Timeout: 10 * time.Second,
		})
		if execErr != nil {
			t.Fatalf("unexpected transport error: %v", execErr)
		}
		if res.ExitCode == 0 {
			t.Fatalf("expected non-zero exit code")
		}
		if res.Stage != execution.StageCompilation {
			t.Fatalf("Stage = %q, want %q", res.Stage, execution.StageCompilation)
		}
		if strings.Contains(res.Stderr, runtime.CompilationFailureMarker) {
			t.Fatalf("marker should have been stripped from Stderr: %q", res.Stderr)
		}
	})
}

func TestAdapterFailureCategoriesAndGuaranteedCleanup(t *testing.T) {
	t.Run("claim provisioning failure", func(t *testing.T) {
		adapter, _ := sandbox.NewAdapter(func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			return nil, errors.New("warm pool exhausted")
		}, 5*time.Second, nil, nil)

		_, err := adapter.Execute(context.Background(), execution.Request{Source: "package main\nfunc main(){}"})
		if got := execution.CategoryOf(err); got != execution.CategoryProvisioning {
			t.Fatalf("category = %q, want %q", got, execution.CategoryProvisioning)
		}
	})

	t.Run("upload failure still closes claim", func(t *testing.T) {
		mockSB := &mockClaimedSandbox{
			claimName:   "claim-abc",
			sandboxName: "sb-abc",
			writeErr:    errors.New("router 502 bad gateway"),
		}
		adapter, _ := sandbox.NewAdapter(func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			return mockSB, nil
		}, 5*time.Second, nil, nil)

		_, err := adapter.Execute(context.Background(), execution.Request{Source: "package main\nfunc main(){}"})
		if got := execution.CategoryOf(err); got != execution.CategoryRouter {
			t.Fatalf("category = %q, want %q", got, execution.CategoryRouter)
		}
		if !mockSB.closed {
			t.Fatalf("expected sandbox claim to be closed on upload failure")
		}
	})

	t.Run("cleanup failure surfaces CategoryCleanup", func(t *testing.T) {
		mockSB := &mockClaimedSandbox{
			claimName:   "claim-xyz",
			sandboxName: "sb-xyz",
			runResult:   &k8ssandbox.ExecutionResult{Stdout: "ok\n", ExitCode: 0},
			closeErr:    errors.New("apiserver unavailable during delete"),
		}
		adapter, _ := sandbox.NewAdapter(func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			return mockSB, nil
		}, 5*time.Second, nil, nil)

		_, err := adapter.Execute(context.Background(), execution.Request{Source: "package main\nfunc main(){}"})
		if got := execution.CategoryOf(err); got != execution.CategoryCleanup {
			t.Fatalf("category = %q, want %q (err=%v)", got, execution.CategoryCleanup, err)
		}
	})
	t.Run("invalid claimed sandbox name fails closed and still closes claim", func(t *testing.T) {
		mockSB := &mockClaimedSandbox{
			claimName:   "claim-bad",
			sandboxName: "bad.sandbox.evil.com",
			runResult:   &k8ssandbox.ExecutionResult{Stdout: "ok\n", ExitCode: 0},
		}
		adapter, _ := sandbox.NewAdapter(func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			return mockSB, nil
		}, 5*time.Second, nil, nil)

		_, err := adapter.Execute(context.Background(), execution.Request{Source: "package main\nfunc main(){}"})
		if got := execution.CategoryOf(err); got != execution.CategoryProvisioning {
			t.Fatalf("category = %q, want %q (err=%v)", got, execution.CategoryProvisioning, err)
		}
		if !mockSB.closed {
			t.Fatalf("expected sandbox claim to be closed when sandbox name is invalid")
		}
	})
}

func TestBuildSDKOptionsAndBearerTokenTransport(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("my-projected-k8s-jwt\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var gotAuthHeader string
	routerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer routerTS.Close()

	cfg := config.Default()
	cfg.RouterURL = routerTS.URL
	cfg.Connectivity = config.ConnectivityDirect
	cfg.RouterTokenFile = tokenFile

	opts, err := sandbox.BuildSDKOptions(cfg)
	if err != nil {
		t.Fatalf("BuildSDKOptions: %v", err)
	}
	if opts.Runtime != k8ssandbox.RuntimeLegacyPython {
		t.Fatalf("opts.Runtime = %q, want %q", opts.Runtime, k8ssandbox.RuntimeLegacyPython)
	}
	if !opts.DisablePodIPRouting {
		t.Fatalf("opts.DisablePodIPRouting = false, want true")
	}
	if opts.APIURL != routerTS.URL {
		t.Fatalf("opts.APIURL = %q, want %q", opts.APIURL, routerTS.URL)
	}
	if opts.Connectivity != k8ssandbox.ConnectivityPortForward {
		t.Fatalf("opts.Connectivity = %v, want ConnectivityPortForward when APIURL is set", opts.Connectivity)
	}

	client := &http.Client{Transport: opts.HTTPTransport}
	req, err := http.NewRequest(http.MethodGet, routerTS.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Sandbox-ID", "valid-sandbox-01")
	req.Header.Set("X-Sandbox-Namespace", "agent-sandbox")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET routerTS: %v", err)
	}
	_ = resp.Body.Close()

	if gotAuthHeader != "Bearer my-projected-k8s-jwt" {
		t.Fatalf("Authorization header = %q, want %q", gotAuthHeader, "Bearer my-projected-k8s-jwt")
	}

	// Verify X-Sandbox-Pod-IP is rejected when DisablePodIPRouting is true.
	podIPReq, _ := http.NewRequest(http.MethodGet, routerTS.URL, nil)
	podIPReq.Header.Set("X-Sandbox-Pod-IP", "10.24.0.15")
	if _, err := client.Do(podIPReq); err == nil {
		t.Fatalf("expected error when X-Sandbox-Pod-IP is sent with DisablePodIPRouting=true")
	}

	// Verify invalid X-Sandbox-ID and X-Sandbox-Namespace headers are rejected.
	badIDReq, _ := http.NewRequest(http.MethodGet, routerTS.URL, nil)
	badIDReq.Header.Set("X-Sandbox-ID", "bad.sandbox.name")
	if _, err := client.Do(badIDReq); err == nil {
		t.Fatalf("expected error for invalid X-Sandbox-ID header")
	}
	badNSReq, _ := http.NewRequest(http.MethodGet, routerTS.URL, nil)
	badNSReq.Header.Set("X-Sandbox-Namespace", "BAD_NS")
	if _, err := client.Do(badNSReq); err == nil {
		t.Fatalf("expected error for invalid X-Sandbox-Namespace header")
	}

	// Verify fail-closed behavior when configured token file is missing.
	cfgMissing := cfg
	cfgMissing.RouterTokenFile = filepath.Join(t.TempDir(), "does-not-exist")
	optsMissing, err := sandbox.BuildSDKOptions(cfgMissing)
	if err != nil {
		t.Fatalf("BuildSDKOptions(missing): %v", err)
	}
	missingClient := &http.Client{Transport: optsMissing.HTTPTransport}
	if _, err := missingClient.Get(routerTS.URL); err == nil {
		t.Fatalf("expected error when RouterTokenFile is unreadable, got nil")
	}

	// Verify fail-closed behavior when configured token file is empty or whitespace-only.
	emptyTokenFile := filepath.Join(t.TempDir(), "empty-token")
	if err := os.WriteFile(emptyTokenFile, []byte("   \n\t  "), 0o600); err != nil {
		t.Fatalf("WriteFile(empty): %v", err)
	}
	cfgEmpty := cfg
	cfgEmpty.RouterTokenFile = emptyTokenFile
	optsEmpty, err := sandbox.BuildSDKOptions(cfgEmpty)
	if err != nil {
		t.Fatalf("BuildSDKOptions(empty): %v", err)
	}
	emptyClient := &http.Client{Transport: optsEmpty.HTTPTransport}
	if _, err := emptyClient.Get(routerTS.URL); err == nil {
		t.Fatalf("expected error when RouterTokenFile is empty/whitespace, got nil")
	}

	// Verify ConnectivityInClusterService mapping.
	cfgInCluster := config.Default()
	cfgInCluster.Connectivity = config.ConnectivityInClusterService
	optsInCluster, err := sandbox.BuildSDKOptions(cfgInCluster)
	if err != nil {
		t.Fatalf("BuildSDKOptions(in-cluster-service): %v", err)
	}
	if optsInCluster.Connectivity != k8ssandbox.ConnectivityInClusterService {
		t.Fatalf("optsInCluster.Connectivity = %v, want ConnectivityInClusterService", optsInCluster.Connectivity)
	}
}

func TestManifestAndRouterConfigurationConsistency(t *testing.T) {
	t.Parallel()
	cfg := config.Default()

	readManifest := func(relPath string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "..", relPath))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", relPath, err)
		}
		return string(raw)
	}

	routerYAML := readManifest("deploy/base/sandbox-router.yaml")
	rbacYAML := readManifest("deploy/base/rbac.yaml")
	agentYAML := readManifest("deploy/base/agent-deployment.yaml")
	templateYAML := readManifest("deploy/base/sandbox-template.yaml")
	warmPoolYAML := readManifest("deploy/base/sandbox-warmpool.yaml")
	netpolYAML := readManifest("deploy/base/networkpolicies.yaml")

	// 1. Router authorization cannot silently revert to allow-all or optional token mode.
	if strings.Contains(strings.ToLower(routerYAML), "allow-all") {
		t.Fatalf("deploy/base/sandbox-router.yaml must not contain allow-all")
	}
	for _, requiredArg := range []string{
		"--authz-mode=tokenreview",
		"--authz-tokenreview-require-token=true",
		"--authz-tokenreview-audiences=" + cfg.RouterAudience,
		"--cache-enabled=true",
		"--cache-namespace=" + cfg.SandboxNamespace,
	} {
		if !strings.Contains(routerYAML, requiredArg) {
			t.Fatalf("deploy/base/sandbox-router.yaml missing required arg %q", requiredArg)
		}
	}

	// 2. Agent deployment must match default config for namespace, warm pool, template, router URL, audience, and DisablePodIPRouting.
	for _, expectedSnippet := range []string{
		`value: "` + cfg.SandboxNamespace + `"`,
		`value: "` + cfg.WarmPoolName + `"`,
		`value: "` + cfg.TemplateName + `"`,
		`value: "` + cfg.RouterURL + `"`,
		`name: SANDBOX_DISABLE_POD_IP_ROUTING`,
		`audience: ` + cfg.RouterAudience,
	} {
		if !strings.Contains(agentYAML, expectedSnippet) {
			t.Fatalf("deploy/base/agent-deployment.yaml missing expected snippet %q", expectedSnippet)
		}
	}

	// 3. Cache RBAC must be namespace-scoped Role/RoleBinding in agent-sandbox for pods get/list/watch, plus tokenreviews create.
	for _, rbacSnippet := range []string{
		"name: sandbox-router-authz-delegator",
		`resources: ["tokenreviews"]`,
		`verbs: ["create"]`,
		"kind: Role\nmetadata:\n  name: sandbox-router-cache-reader\n  namespace: " + cfg.SandboxNamespace,
		`resources: ["pods"]`,
		`verbs: ["get", "list", "watch"]`,
	} {
		if !strings.Contains(rbacYAML, rbacSnippet) {
			t.Fatalf("deploy/base/rbac.yaml missing expected RBAC snippet %q", rbacSnippet)
		}
	}

	// 4. SandboxTemplate and SandboxWarmPool consistency (including GKE gVisor requirements and resource bounds).
	for _, tplSnippet := range []string{
		"name: " + cfg.TemplateName,
		"namespace: " + cfg.SandboxNamespace,
		"service: true",
		"runtimeClassName: gvisor",
		"sandbox.gke.io/runtime: gvisor",
		"automountServiceAccountToken: false",
		"networkPolicyManagement: Unmanaged",
		`cpu: "500m"`,
		`memory: "1Gi"`,
		`cpu: "1000m"`,
		`memory: "2Gi"`,
	} {
		if !strings.Contains(templateYAML, tplSnippet) {
			t.Fatalf("deploy/base/sandbox-template.yaml missing expected snippet %q", tplSnippet)
		}
	}
	if !strings.Contains(warmPoolYAML, "name: "+cfg.WarmPoolName) || !strings.Contains(warmPoolYAML, "name: "+cfg.TemplateName) {
		t.Fatalf("deploy/base/sandbox-warmpool.yaml does not match configured warm pool (%q) or template (%q)", cfg.WarmPoolName, cfg.TemplateName)
	}

	// 5. No public Gateway, HTTPRoute, Ingress, LoadBalancer, NodePort, or forced ARM nodeSelector in deploy manifests.
	for _, manifest := range []struct {
		name    string
		content string
	}{
		{"sandbox-router.yaml", routerYAML},
		{"agent-deployment.yaml", agentYAML},
		{"sandbox-template.yaml", templateYAML},
		{"sandbox-warmpool.yaml", warmPoolYAML},
		{"networkpolicies.yaml", netpolYAML},
	} {
		for _, forbidden := range []string{
			"kind: Gateway",
			"kind: HTTPRoute",
			"kind: Ingress",
			"type: LoadBalancer",
			"type: NodePort",
			"kubernetes.io/arch: arm64",
		} {
			if strings.Contains(manifest.content, forbidden) {
				t.Fatalf("manifest %s contains forbidden setting %q", manifest.name, forbidden)
			}
		}
	}

	// 6. Both agent and runtime Dockerfiles must support multi-arch Buildx builds with pinned multi-platform index digests.
	agentDockerfile := readManifest("Dockerfile")
	runtimeDockerfile := readManifest("runtime/Dockerfile")
	for _, df := range []struct {
		name     string
		content  string
		snippets []string
	}{
		{
			name:    "Dockerfile",
			content: agentDockerfile,
			snippets: []string{
				"FROM --platform=$BUILDPLATFORM golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61 AS builder",
				"ARG TARGETOS",
				"ARG TARGETARCH",
				"FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab",
				"USER 65532:65532",
			},
		},
		{
			name:    "runtime/Dockerfile",
			content: runtimeDockerfile,
			snippets: []string{
				"FROM --platform=$BUILDPLATFORM golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61 AS builder",
				"ARG TARGETOS",
				"ARG TARGETARCH",
				"FROM golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61",
				".seed-platform",
				"USER 65532:65532",
			},
		},
	} {
		for _, want := range df.snippets {
			if !strings.Contains(df.content, want) {
				t.Fatalf("%s missing required multi-arch snippet %q", df.name, want)
			}
		}
	}

	// 7. Overlay manifests must use PROJECT_ID template placeholders and never hardcode hardcoded-project-id.
	devPatchYAML := readManifest("deploy/overlays/dev/agent-config-patch.yaml")
	devKustomizationYAML := readManifest("deploy/overlays/dev/kustomization.yaml")
	for _, m := range []struct {
		name    string
		content string
	}{
		{"deploy/base/agent-deployment.yaml", agentYAML},
		{"deploy/base/sandbox-template.yaml", templateYAML},
		{"deploy/overlays/dev/agent-config-patch.yaml", devPatchYAML},
		{"deploy/overlays/dev/kustomization.yaml", devKustomizationYAML},
	} {
		if strings.Contains(m.content, "hardcoded-project-id") {
			t.Fatalf("%s must not hardcode hardcoded-project-id", m.name)
		}
	}
	if !strings.Contains(devPatchYAML, "adk-sandbox-agent@PROJECT_ID.iam.gserviceaccount.com") {
		t.Fatalf("deploy/overlays/dev/agent-config-patch.yaml missing PROJECT_ID GSA annotation placeholder")
	}
	if !strings.Contains(devKustomizationYAML, "newName: us-central1-docker.pkg.dev/PROJECT_ID/adk-sandbox/sandbox-runtime") {
		t.Fatalf("deploy/overlays/dev/kustomization.yaml missing PROJECT_ID image placeholder")
	}
}

func TestRenderDevOverlayForCustomProject(t *testing.T) {
	t.Parallel()

	var buildCmd *exec.Cmd
	tmpDir := t.TempDir()
	baseDst := filepath.Join(tmpDir, "deploy", "base")
	overlayDst := filepath.Join(tmpDir, "deploy", "overlays", "dev")
	if err := os.MkdirAll(baseDst, 0o755); err != nil {
		t.Fatalf("MkdirAll(baseDst): %v", err)
	}
	if err := os.MkdirAll(overlayDst, 0o755); err != nil {
		t.Fatalf("MkdirAll(overlayDst): %v", err)
	}

	baseSrc := filepath.Join("..", "..", "deploy", "base")
	baseEntries, err := os.ReadDir(baseSrc)
	if err != nil {
		t.Fatalf("ReadDir(baseSrc): %v", err)
	}
	for _, entry := range baseEntries {
		if entry.IsDir() {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(baseSrc, entry.Name()))
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", entry.Name(), rErr)
		}
		if wErr := os.WriteFile(filepath.Join(baseDst, entry.Name()), raw, 0o600); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", entry.Name(), wErr)
		}
	}

	const (
		testProject  = "demo-custom-project-99"
		testLocation = "europe-west1"
	)

	overlaySrc := filepath.Join("..", "..", "deploy", "overlays", "dev")
	for _, fileName := range []string{"agent-config-patch.yaml", "kustomization.yaml"} {
		raw, rErr := os.ReadFile(filepath.Join(overlaySrc, fileName))
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", fileName, rErr)
		}
		rendered := string(raw)
		if fileName == "kustomization.yaml" {
			rendered = strings.ReplaceAll(
				rendered,
				"newName: us-central1-docker.pkg.dev/PROJECT_ID/adk-sandbox/",
				"newName: "+testLocation+"-docker.pkg.dev/"+testProject+"/adk-sandbox/",
			)
		} else {
			rendered = strings.ReplaceAll(rendered, "PROJECT_ID", testProject)
			rendered = strings.ReplaceAll(rendered, `"us-central1"`, `"`+testLocation+`"`)
		}
		if wErr := os.WriteFile(filepath.Join(overlayDst, fileName), []byte(rendered), 0o600); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", fileName, wErr)
		}
	}

	if _, err := exec.LookPath("kustomize"); err == nil {
		buildCmd = exec.Command("kustomize", "build", overlayDst)
	} else if _, err := exec.LookPath("kubectl"); err == nil {
		buildCmd = exec.Command("kubectl", "kustomize", overlayDst)
	} else {
		t.Skip("neither kustomize nor kubectl is installed in PATH")
	}

	outBytes, err := buildCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("kustomize render failed: %v\n%s", err, string(outBytes))
	}
	out := string(outBytes)

	for _, want := range []string{
		"iam.gke.io/gcp-service-account: adk-sandbox-agent@" + testProject + ".iam.gserviceaccount.com",
		"value: " + testProject,
		"value: " + testLocation,
		"image: " + testLocation + "-docker.pkg.dev/" + testProject + "/adk-sandbox/sandbox-runtime:latest",
		"image: " + testLocation + "-docker.pkg.dev/" + testProject + "/adk-sandbox/adk-agent:latest",
		"image: " + testLocation + "-docker.pkg.dev/" + testProject + "/adk-sandbox/sandbox-router-go:v1.0.6",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered manifest missing expected substitution %q", want)
		}
	}

	for _, forbidden := range []string{
		"PROJECT_ID",
		"REPLACE_WITH_PROJECT_ID",
		"your-gcp-project-id",
		"hardcoded-project-id",
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("rendered manifest still contains unreplaced or hardcoded token %q", forbidden)
		}
	}
}
