package runtime_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	stdruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
)

func newTestServer(t *testing.T, modifyCfg func(*runtime.Config)) (*httptest.Server, string) {
	t.Helper()
	workDir := t.TempDir()
	cfg := runtime.DefaultConfig()
	cfg.WorkspaceDir = workDir
	cfg.DefaultTimeout = 10 * time.Second
	cfg.MaxTimeout = 15 * time.Second
	if modifyCfg != nil {
		modifyCfg(&cfg)
	}
	srv, err := runtime.NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, workDir
}

func noRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func uploadFile(t *testing.T, baseURL, filename, content string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, baseURL+"/upload", &buf)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := noRedirectClient().Do(req)
	if err != nil {
		t.Fatalf("Do upload: %v", err)
	}
	return resp
}

func executeCommand(t *testing.T, baseURL, command string) runtime.ExecOutput {
	t.Helper()
	body, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	resp, err := noRedirectClient().Post(baseURL+"/execute", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Post /execute: %v", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("/execute status = %d, body = %s", resp.StatusCode, string(raw))
	}
	var out runtime.ExecOutput
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("Decode ExecOutput: %v", err)
	}
	return out
}

func TestRuntimeCompileAndRunSuccessAndCleanup(t *testing.T) {
	ts, workDir := newTestServer(t, nil)
	client := noRedirectClient()

	src := `package main
import (
	"fmt"
	"os"
)
func main() {
	fmt.Printf("hello %v\n", os.Args[1:])
	fmt.Fprintln(os.Stderr, "diagnostic-stderr-ok")
}
`
	// 1. POST /upload
	resp := uploadFile(t, ts.URL, "staged_1.go", src)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", resp.StatusCode)
	}

	// 2. GET /exists/{path} before execution
	existsResp, err := client.Get(ts.URL + "/exists/staged_1.go")
	if err != nil {
		t.Fatalf("GET /exists/staged_1.go: %v", err)
	}
	var existsPayload struct {
		Path   string `json:"path"`
		Exists bool   `json:"exists"`
	}
	if err := json.NewDecoder(existsResp.Body).Decode(&existsPayload); err != nil {
		t.Fatalf("decode /exists: %v", err)
	}
	_ = existsResp.Body.Close()
	if !existsPayload.Exists {
		t.Fatalf("expected staged_1.go to exist after upload")
	}

	// 3. GET /list/{path} before execution
	listResp, err := client.Get(ts.URL + "/list/%2E")
	if err != nil {
		t.Fatalf("GET /list/%%2E: %v", err)
	}
	listRaw, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || !strings.Contains(string(listRaw), "staged_1.go") {
		t.Fatalf("expected /list/%%2E to include staged_1.go, got status=%d body=%s", listResp.StatusCode, string(listRaw))
	}

	// 4. GET /download/{path} before execution
	dlResp, err := client.Get(ts.URL + "/download/staged_1.go")
	if err != nil {
		t.Fatalf("GET /download/staged_1.go: %v", err)
	}
	dlRaw, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || string(dlRaw) != src {
		t.Fatalf("unexpected /download/staged_1.go status=%d body=%q", dlResp.StatusCode, string(dlRaw))
	}

	// 5. POST /execute
	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: "staged_1.go",
		Args:       []string{"gke", "sandbox"},
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("EncodeRunGoCommand: %v", err)
	}

	out := executeCommand(t, ts.URL, cmdStr)
	if out.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %s", out.ExitCode, out.Stderr)
	}
	if strings.TrimSpace(out.Stdout) != "hello [gke sandbox]" {
		t.Fatalf("Stdout = %q, want %q", out.Stdout, "hello [gke sandbox]\n")
	}
	if strings.TrimSpace(out.Stderr) != "diagnostic-stderr-ok" {
		t.Fatalf("Stderr = %q, want %q", out.Stderr, "diagnostic-stderr-ok\n")
	}

	// 6. Verify both the staged upload file and temporary build/run directories were cleaned up via /exists and filesystem check.
	existsAfterResp, err := client.Get(ts.URL + "/exists/staged_1.go")
	if err != nil {
		t.Fatalf("GET /exists/staged_1.go after execute: %v", err)
	}
	if err := json.NewDecoder(existsAfterResp.Body).Decode(&existsPayload); err != nil {
		t.Fatalf("decode /exists after execute: %v", err)
	}
	_ = existsAfterResp.Body.Close()
	if existsPayload.Exists {
		t.Fatalf("expected staged_1.go to be removed after execution")
	}

	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected clean workspace after execution, found leftover entries: %v", names)
	}
}

func TestRuntimeRejectsArbitraryShellCommandsAndMalformedRequests(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	client := noRedirectClient()

	shellCommands := []string{
		"id",
		"sh -c 'cat /etc/passwd'",
		"/bin/sh -c env",
		"run-go not-valid-base64!!!",
	}

	for _, cmd := range shellCommands {
		body, _ := json.Marshal(map[string]string{"command": cmd})
		resp, err := client.Post(ts.URL+"/execute", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("Post /execute (%q): %v", cmd, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("command %q: status = %d, want 400 Bad Request", cmd, resp.StatusCode)
		}
	}

	// Malformed JSON body must be rejected with 400.
	resp, err := client.Post(ts.URL+"/execute", "application/json", strings.NewReader("{bad json"))
	if err != nil {
		t.Fatalf("Post malformed JSON: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d, want 400", resp.StatusCode)
	}

	// Non-.go file upload must be rejected with 400.
	nonGoResp := uploadFile(t, ts.URL, "script.sh", "#!/bin/sh\necho pwned\n")
	_ = nonGoResp.Body.Close()
	if nonGoResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-.go upload status = %d, want 400", nonGoResp.StatusCode)
	}
}

func TestRuntimeOversizedUploadRejected(t *testing.T) {
	ts, _ := newTestServer(t, func(cfg *runtime.Config) {
		cfg.MaxUploadBytes = 256
	})

	oversized := "package main\n//" + strings.Repeat("x", 512)
	resp := uploadFile(t, ts.URL, "big.go", oversized)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want 413", resp.StatusCode)
	}
}

func TestRuntimeWireEndpointsMatchSDKNoRedirectContract(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	client := noRedirectClient()

	src := "package main\nfunc main() {}\n"
	upResp := uploadFile(t, ts.URL, "wire_check.go", src)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", upResp.StatusCode)
	}

	// SDK Exists(".") sends GET /exists/%2E with redirects disabled.
	existsRootResp, err := client.Get(ts.URL + "/exists/%2E")
	if err != nil {
		t.Fatalf("GET /exists/%%2E: %v", err)
	}
	_ = existsRootResp.Body.Close()
	if existsRootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /exists/%%2E status = %d, want 200 (must not redirect)", existsRootResp.StatusCode)
	}

	// SDK Exists("wire_check.go")
	existsFileResp, err := client.Get(ts.URL + "/exists/wire_check.go")
	if err != nil {
		t.Fatalf("GET /exists/wire_check.go: %v", err)
	}
	var existsPayload struct {
		Exists bool `json:"exists"`
	}
	if err := json.NewDecoder(existsFileResp.Body).Decode(&existsPayload); err != nil {
		t.Fatalf("decode exists: %v", err)
	}
	_ = existsFileResp.Body.Close()
	if !existsPayload.Exists {
		t.Fatalf("expected wire_check.go to exist")
	}

	// SDK List(".") sends GET /list/%2E with redirects disabled.
	listResp, err := client.Get(ts.URL + "/list/%2E")
	if err != nil {
		t.Fatalf("GET /list/%%2E: %v", err)
	}
	if listResp.StatusCode != http.StatusOK {
		_ = listResp.Body.Close()
		t.Fatalf("GET /list/%%2E status = %d, want 200 (must not redirect)", listResp.StatusCode)
	}
	var entries []struct {
		Name    string  `json:"name"`
		Size    int64   `json:"size"`
		Type    string  `json:"type"`
		ModTime float64 `json:"mod_time"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&entries); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	_ = listResp.Body.Close()
	if len(entries) != 1 || entries[0].Name != "wire_check.go" || entries[0].Type != "file" {
		t.Fatalf("unexpected list entries: %+v", entries)
	}

	// SDK Read("wire_check.go") sends GET /download/wire_check.go.
	dlResp, err := client.Get(ts.URL + "/download/wire_check.go")
	if err != nil {
		t.Fatalf("GET /download/wire_check.go: %v", err)
	}
	downloaded, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || string(downloaded) != src {
		t.Fatalf("download status=%d body=%q, want %q", dlResp.StatusCode, string(downloaded), src)
	}
}

func TestRuntimeConcurrentExecutionsDoNotShareState(t *testing.T) {
	ts, workDir := newTestServer(t, nil)

	const workers = 5
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			stagedName := fmt.Sprintf("concurrent_%d.go", id)
			src := fmt.Sprintf(`package main
import (
	"fmt"
	"os"
)
func main() {
	if _, err := os.Stat("marker.txt"); err == nil {
		fmt.Println("LEAKED_MARKER")
		os.Exit(9)
	}
	_ = os.WriteFile("marker.txt", []byte("worker-%d"), 0o600)
	fmt.Printf("worker-%d-ok\n")
}
`, id, id)
			resp := uploadFile(t, ts.URL, stagedName, src)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("worker %d upload status %d", id, resp.StatusCode)
				return
			}
			cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
				StagedFile: stagedName,
				Timeout:    10 * time.Second,
			})
			if err != nil {
				errCh <- err
				return
			}
			out := executeCommand(t, ts.URL, cmdStr)
			if out.ExitCode != 0 {
				errCh <- fmt.Errorf("worker %d exit=%d stderr=%s", id, out.ExitCode, out.Stderr)
				return
			}
			want := fmt.Sprintf("worker-%d-ok", id)
			if strings.TrimSpace(out.Stdout) != want {
				errCh <- fmt.Errorf("worker %d stdout=%q, want %q", id, out.Stdout, want)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty workspace after concurrent runs, got %d entries", len(entries))
	}
}

func TestRuntimeCompilationFailureIsClassified(t *testing.T) {
	ts, _ := newTestServer(t, nil)

	src := `package main
func main() {
	undefinedIdentifier()
}
`
	resp := uploadFile(t, ts.URL, "staged_bad.go", src)
	_ = resp.Body.Close()

	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: "staged_bad.go",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("EncodeRunGoCommand: %v", err)
	}

	out := executeCommand(t, ts.URL, cmdStr)
	if out.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on compile failure")
	}
	if !strings.HasPrefix(out.Stderr, runtime.CompilationFailureMarker) {
		t.Fatalf("expected CompilationFailureMarker in stderr; got: %q", out.Stderr)
	}
	if !strings.Contains(out.Stderr, "undefinedIdentifier") {
		t.Fatalf("expected compiler diagnostic in stderr; got: %q", out.Stderr)
	}
}

func TestRuntimeNonZeroExitCode(t *testing.T) {
	ts, _ := newTestServer(t, nil)

	src := `package main
import (
	"fmt"
	"os"
)
func main() {
	fmt.Fprintln(os.Stderr, "custom runtime error")
	os.Exit(42)
}
`
	resp := uploadFile(t, ts.URL, "staged_exit.go", src)
	_ = resp.Body.Close()

	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: "staged_exit.go",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("EncodeRunGoCommand: %v", err)
	}

	out := executeCommand(t, ts.URL, cmdStr)
	if out.ExitCode != 42 {
		t.Fatalf("ExitCode = %d, want 42 (stderr=%s)", out.ExitCode, out.Stderr)
	}
	if strings.HasPrefix(out.Stderr, runtime.CompilationFailureMarker) {
		t.Fatalf("runtime failure should not carry CompilationFailureMarker")
	}
	if !strings.Contains(out.Stderr, "custom runtime error") {
		t.Fatalf("stderr = %q, want 'custom runtime error'", out.Stderr)
	}
}

func TestRuntimeExecutionTimeoutKillsProcess(t *testing.T) {
	ts, _ := newTestServer(t, nil)

	src := `package main
import "time"
func main() {
	time.Sleep(30 * time.Second)
}
`
	resp := uploadFile(t, ts.URL, "staged_sleep.go", src)
	_ = resp.Body.Close()

	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: "staged_sleep.go",
		Timeout:    1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("EncodeRunGoCommand: %v", err)
	}

	start := time.Now()
	out := executeCommand(t, ts.URL, cmdStr)
	elapsed := time.Since(start)

	if out.ExitCode != 124 {
		t.Fatalf("ExitCode = %d, want 124 on timeout (stderr=%s)", out.ExitCode, out.Stderr)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("timeout took too long (%s), process was not killed promptly", elapsed)
	}
}

func TestRuntimeOutputTruncation(t *testing.T) {
	ts, _ := newTestServer(t, func(cfg *runtime.Config) {
		cfg.MaxOutputBytes = 128
	})

	src := `package main
import (
	"fmt"
	"strings"
)
func main() {
	fmt.Print(strings.Repeat("A", 1024))
}
`
	resp := uploadFile(t, ts.URL, "staged_loud.go", src)
	_ = resp.Body.Close()

	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: "staged_loud.go",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("EncodeRunGoCommand: %v", err)
	}

	out := executeCommand(t, ts.URL, cmdStr)
	if out.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr = %s", out.ExitCode, out.Stderr)
	}
	if !strings.HasSuffix(out.Stdout, "... [output truncated]") {
		t.Fatalf("expected truncated stdout suffix, got len=%d: %q", len(out.Stdout), out.Stdout)
	}
}

func TestRuntimeRejectsPathTraversal(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	client := noRedirectClient()

	for _, endpoint := range []string{
		"/download/..%2F..%2Fetc%2Fpasswd",
		"/list/..%2F..%2Fetc",
		"/exists/..%2F..%2Fetc%2Fpasswd",
	} {
		resp, err := client.Get(ts.URL + endpoint)
		if err != nil {
			t.Fatalf("Get %s: %v", endpoint, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s traversal status = %d, want 400", endpoint, resp.StatusCode)
		}
	}
}

func TestGoCacheSeedingArchitectureSafety(t *testing.T) {
	t.Parallel()

	t.Run("compatible platform stamp copies seed and stamps target", func(t *testing.T) {
		seedDir := t.TempDir()
		targetDir := t.TempDir()

		stamp := runtime.ExpectedGoCachePlatformStamp("linux", "amd64", "go1.27.2")
		if err := os.WriteFile(filepath.Join(seedDir, runtime.GoCacheSeedPlatformFile), []byte(stamp+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(.seed-platform): %v", err)
		}
		subDir := filepath.Join(seedDir, "0a")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		artifactPath := filepath.Join(subDir, "entry-a")
		if err := os.WriteFile(artifactPath, []byte("compiled-amd64-artifact"), 0o600); err != nil {
			t.Fatalf("WriteFile(artifact): %v", err)
		}

		seeded, err := runtime.SeedGoCacheDir(seedDir, targetDir, "linux", "amd64", "go1.27.2")
		if err != nil {
			t.Fatalf("SeedGoCacheDir error: %v", err)
		}
		if !seeded {
			t.Fatalf("expected seeded = true")
		}

		copied, err := os.ReadFile(filepath.Join(targetDir, "0a", "entry-a"))
		if err != nil {
			t.Fatalf("expected artifact to be copied: %v", err)
		}
		if string(copied) != "compiled-amd64-artifact" {
			t.Fatalf("copied artifact = %q, want %q", string(copied), "compiled-amd64-artifact")
		}

		markerRaw, err := os.ReadFile(filepath.Join(targetDir, runtime.GoCacheSeededMarkerFile))
		if err != nil {
			t.Fatalf("expected .seeded marker: %v", err)
		}
		if strings.TrimSpace(string(markerRaw)) != stamp {
			t.Fatalf("marker = %q, want %q", strings.TrimSpace(string(markerRaw)), stamp)
		}
	})

	t.Run("incompatible architecture seed is rejected and not copied", func(t *testing.T) {
		seedDir := t.TempDir()
		targetDir := t.TempDir()

		armStamp := runtime.ExpectedGoCachePlatformStamp("linux", "arm64", "go1.27.2")
		if err := os.WriteFile(filepath.Join(seedDir, runtime.GoCacheSeedPlatformFile), []byte(armStamp+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(.seed-platform): %v", err)
		}
		subDir := filepath.Join(seedDir, "0b")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(subDir, "arm64-only"), []byte("arm64-obj"), 0o600); err != nil {
			t.Fatalf("WriteFile(artifact): %v", err)
		}

		seeded, err := runtime.SeedGoCacheDir(seedDir, targetDir, "linux", "amd64", "go1.27.2")
		if err == nil {
			t.Fatalf("expected error when seeding linux/arm64 cache into linux/amd64 runtime")
		}
		if seeded {
			t.Fatalf("expected seeded = false on architecture mismatch")
		}
		if _, statErr := os.Stat(filepath.Join(targetDir, "0b", "arm64-only")); !os.IsNotExist(statErr) {
			t.Fatalf("incompatible cache artifact must not be copied into targetDir")
		}
	})

	t.Run("missing .seed-platform stamp is rejected", func(t *testing.T) {
		seedDir := t.TempDir()
		targetDir := t.TempDir()

		if err := os.WriteFile(filepath.Join(seedDir, "unverified"), []byte("data"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		seeded, err := runtime.SeedGoCacheDir(seedDir, targetDir, "linux", "amd64", "go1.27.2")
		if err == nil || seeded {
			t.Fatalf("expected unverified seed dir without .seed-platform to be rejected")
		}
	})

	t.Run("stale target cache from incompatible architecture is purged before re-seeding", func(t *testing.T) {
		seedDir := t.TempDir()
		targetDir := t.TempDir()

		// Populate targetDir with a stale linux/arm64 marker and artifact.
		staleMarker := runtime.ExpectedGoCachePlatformStamp("linux", "arm64", "go1.27.2")
		if err := os.WriteFile(filepath.Join(targetDir, runtime.GoCacheSeededMarkerFile), []byte(staleMarker+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(.seeded): %v", err)
		}
		if err := os.WriteFile(filepath.Join(targetDir, "stale-arm64-entry"), []byte("stale"), 0o600); err != nil {
			t.Fatalf("WriteFile(stale): %v", err)
		}

		// Seed for linux/amd64.
		amdStamp := runtime.ExpectedGoCachePlatformStamp("linux", "amd64", "go1.27.2")
		if err := os.WriteFile(filepath.Join(seedDir, runtime.GoCacheSeedPlatformFile), []byte(amdStamp+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(.seed-platform): %v", err)
		}
		if err := os.WriteFile(filepath.Join(seedDir, "fresh-amd64-entry"), []byte("fresh"), 0o600); err != nil {
			t.Fatalf("WriteFile(fresh): %v", err)
		}

		seeded, err := runtime.SeedGoCacheDir(seedDir, targetDir, "linux", "amd64", "go1.27.2")
		if err != nil || !seeded {
			t.Fatalf("SeedGoCacheDir failed: seeded=%v err=%v", seeded, err)
		}
		if _, statErr := os.Stat(filepath.Join(targetDir, "stale-arm64-entry")); !os.IsNotExist(statErr) {
			t.Fatalf("expected stale-arm64-entry to be purged from targetDir")
		}
		if _, statErr := os.Stat(filepath.Join(targetDir, "fresh-amd64-entry")); statErr != nil {
			t.Fatalf("expected fresh-amd64-entry to exist in targetDir: %v", statErr)
		}
	})
}

func TestVerifyGoToolchainPlatform(t *testing.T) {
	t.Parallel()
	cfg := runtime.DefaultConfig()
	if err := runtime.VerifyGoToolchainPlatform(cfg.GoBinary, stdruntime.GOOS, stdruntime.GOARCH); err != nil {
		t.Fatalf("VerifyGoToolchainPlatform(%s, %s, %s) failed: %v", cfg.GoBinary, stdruntime.GOOS, stdruntime.GOARCH, err)
	}
	if err := runtime.VerifyGoToolchainPlatform(cfg.GoBinary, stdruntime.GOOS, "incompatible-arch"); err == nil {
		t.Fatalf("expected VerifyGoToolchainPlatform to fail when requested arch does not match")
	}
}
