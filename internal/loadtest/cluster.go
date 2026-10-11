package loadtest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// VerifyClusterContext checks that the active kubectl context matches the expected dev cluster and namespace.
func VerifyClusterContext(ctx context.Context, expectedContext, namespace string) (string, error) {
	out, err := runKubectl(ctx, "config", "current-context")
	if err != nil {
		return "", fmt.Errorf("read current kubectl context: %w", err)
	}
	current := strings.TrimSpace(out)
	if current == "" {
		return "", errors.New("current kubectl context is empty")
	}
	if expectedContext != "" && current != expectedContext {
		return current, fmt.Errorf("kubectl context mismatch: got %q, want %q", current, expectedContext)
	}
	if _, err := runKubectl(ctx, "get", "namespace", namespace, "-o", "name"); err != nil {
		return current, fmt.Errorf("verify namespace %q on context %q: %w", namespace, current, err)
	}
	return current, nil
}

// CaptureClusterSnapshot inspects the live GKE cluster state in the target namespace using read-only kubectl calls.
func CaptureClusterSnapshot(ctx context.Context, namespace, warmPoolName string) (*ClusterSnapshot, error) {
	currentCtx, err := runKubectl(ctx, "config", "current-context")
	if err != nil {
		return nil, err
	}

	snap := &ClusterSnapshot{
		CapturedAt:          time.Now().UTC(),
		Context:             strings.TrimSpace(currentCtx),
		Namespace:           namespace,
		ActiveSandboxClaims: []string{},
	}

	agentStatus, err := inspectDeploymentStatus(ctx, namespace, "adk-agent", "app.kubernetes.io/name=adk-agent")
	if err != nil {
		return nil, fmt.Errorf("inspect adk-agent status: %w", err)
	}
	snap.AgentDeployment = agentStatus

	routerStatus, err := inspectDeploymentStatus(ctx, namespace, "sandbox-router", "app.kubernetes.io/name=sandbox-router")
	if err != nil {
		return nil, fmt.Errorf("inspect sandbox-router status: %w", err)
	}
	snap.RouterDeployment = routerStatus

	wpReady, wpDesired, err := inspectWarmPool(ctx, namespace, warmPoolName)
	if err == nil {
		snap.WarmPoolReady = wpReady
		snap.WarmPoolDesired = wpDesired
	}

	sandboxesOut, err := runKubectl(ctx, "-n", namespace, "get", "sandboxes.agents.x-k8s.io", "-o", "jsonpath={.items[*].metadata.name}")
	if err == nil {
		fields := strings.Fields(strings.TrimSpace(sandboxesOut))
		snap.ActiveSandboxes = len(fields)
	}

	claims, err := ListSandboxClaims(ctx, namespace)
	if err == nil {
		snap.ActiveSandboxClaims = claims
		snap.ActiveClaimCount = len(claims)
	}

	snap.RecentWarningEvents = fetchRecentWarningEvents(ctx, namespace)
	snap.RouterErrorLogs = fetchRecentRouterErrors(ctx, namespace)
	snap.RouterMetrics = scrapeAllRouterPodsMetrics(ctx, namespace)

	return snap, nil
}

// ListSandboxClaims returns the sorted names of all SandboxClaim resources currently in namespace.
func ListSandboxClaims(ctx context.Context, namespace string) ([]string, error) {
	out, err := runKubectl(ctx, "-n", namespace, "get", "sandboxclaims.extensions.agents.x-k8s.io", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(strings.TrimSpace(out))
	slices.Sort(fields)
	return fields, nil
}

// WaitForTestClaimsCleanup polls Kubernetes until none of the task ClaimNames remain in the namespace,
// returning any claims that still exist after timeout.
func WaitForTestClaimsCleanup(ctx context.Context, namespace string, tasks []TaskResult, timeout time.Duration) ([]string, error) {
	claimSet := make(map[string]struct{})
	for _, t := range tasks {
		if strings.TrimSpace(t.ClaimName) != "" {
			claimSet[strings.TrimSpace(t.ClaimName)] = struct{}{}
		}
	}

	deadline := time.Now().Add(timeout)
	for {
		active, err := ListSandboxClaims(ctx, namespace)
		if err != nil {
			return nil, err
		}
		var remaining []string
		if len(claimSet) > 0 {
			for _, name := range active {
				if _, ok := claimSet[name]; ok {
					remaining = append(remaining, name)
				}
			}
		} else {
			remaining = active
		}
		if len(remaining) == 0 {
			return []string{}, nil
		}
		if time.Now().After(deadline) {
			return remaining, nil
		}
		select {
		case <-ctx.Done():
			return remaining, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// PortForwardBridge manages a temporary local kubectl port-forward and short-lived ServiceAccount token.
type PortForwardBridge struct {
	LocalURL string
	Token    string
	cmd      *exec.Cmd
	cancel   context.CancelFunc
}

// StartPortForwardBridge mints a short-lived ServiceAccount token for the router audience and starts
// a local kubectl port-forward to the router service on an ephemeral loopback port.
// Calling Close() terminates and reaps the port-forward process immediately.
func StartPortForwardBridge(parentCtx context.Context, namespace, serviceName, serviceAccount, audience string) (*PortForwardBridge, error) {
	tokenOut, err := runKubectl(parentCtx, "-n", namespace, "create", "token", serviceAccount, "--audience="+audience)
	if err != nil {
		return nil, fmt.Errorf("mint serviceaccount token for %s/%s: %w", namespace, serviceAccount, err)
	}
	token := strings.TrimSpace(tokenOut)
	if token == "" {
		return nil, errors.New("minted serviceaccount token is empty")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("allocate ephemeral local port: %w", err)
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	pfCtx, cancel := context.WithCancel(parentCtx)
	cmd := exec.CommandContext(
		pfCtx,
		"kubectl",
		"-n", namespace,
		"port-forward",
		"svc/"+serviceName,
		fmt.Sprintf("%d:8080", localPort),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start kubectl port-forward: %w", err)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	readyDeadline := time.Now().Add(15 * time.Second)
	connected := false
	for time.Now().Before(readyDeadline) {
		conn, dialErr := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			connected = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !connected {
		cancel()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("kubectl port-forward to %s/%s did not become ready on %s (stderr=%s)",
			namespace, serviceName, addr, strings.TrimSpace(stderr.String()))
	}

	return &PortForwardBridge{
		LocalURL: "http://" + addr,
		Token:    token,
		cmd:      cmd,
		cancel:   cancel,
	}, nil
}

// Close terminates and reaps the port-forward child process.
func (b *PortForwardBridge) Close() error {
	if b == nil {
		return nil
	}
	if b.cancel != nil {
		b.cancel()
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_ = b.cmd.Wait()
	}
	return nil
}

func inspectDeploymentStatus(ctx context.Context, namespace, deployName, podSelector string) (WorkloadStatus, error) {
	status := WorkloadStatus{Name: deployName}

	deployJSON, err := runKubectl(ctx, "-n", namespace, "get", "deployment", deployName, "-o", "json")
	if err != nil {
		return status, err
	}
	var d struct {
		Spec struct {
			Replicas int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(deployJSON), &d); err != nil {
		return status, err
	}
	status.TotalReplicas = d.Spec.Replicas
	status.ReadyReplicas = d.Status.ReadyReplicas

	podsJSON, err := runKubectl(ctx, "-n", namespace, "get", "pods", "-l", podSelector, "-o", "json")
	if err == nil {
		var pl struct {
			Items []struct {
				Status struct {
					ContainerStatuses []struct {
						RestartCount int `json:"restartCount"`
					} `json:"containerStatuses"`
				} `json:"status"`
			} `json:"items"`
		}
		if json.Unmarshal([]byte(podsJSON), &pl) == nil {
			for _, item := range pl.Items {
				for _, cs := range item.Status.ContainerStatuses {
					status.RestartCount += cs.RestartCount
				}
			}
		}
	}

	status.Healthy = status.TotalReplicas > 0 && status.ReadyReplicas == status.TotalReplicas
	return status, nil
}

func inspectWarmPool(ctx context.Context, namespace, warmPoolName string) (ready, desired int, err error) {
	raw, err := runKubectl(ctx, "-n", namespace, "get", "sandboxwarmpool.extensions.agents.x-k8s.io", warmPoolName, "-o", "json")
	if err != nil {
		return 0, 0, err
	}
	var wp struct {
		Spec struct {
			Replicas int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(raw), &wp); err != nil {
		return 0, 0, err
	}
	return wp.Status.ReadyReplicas, wp.Spec.Replicas, nil
}

func fetchRecentWarningEvents(ctx context.Context, namespace string) []string {
	out, err := runKubectl(ctx, "-n", namespace, "get", "events", "--field-selector=type=Warning", "-o", "json")
	if err != nil {
		return nil
	}
	var evList struct {
		Items []struct {
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(out), &evList) != nil {
		return nil
	}
	var warnings []string
	start := max(0, len(evList.Items)-10)
	for _, item := range evList.Items[start:] {
		warnings = append(warnings, fmt.Sprintf("%s/%s: %s: %s", item.InvolvedObject.Kind, item.InvolvedObject.Name, item.Reason, item.Message))
	}
	return warnings
}

func fetchRecentRouterErrors(ctx context.Context, namespace string) []string {
	out, err := runKubectl(ctx, "-n", namespace, "logs", "deployment/sandbox-router", "--since=2m", "--tail=100")
	if err != nil {
		return nil
	}
	var errLines []string
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.Contains(line, `"level":"ERROR"`) || strings.Contains(strings.ToLower(line), `"error"`) {
			errLines = append(errLines, line)
		}
	}
	if len(errLines) > 10 {
		errLines = errLines[len(errLines)-10:]
	}
	return errLines
}

func scrapeAllRouterPodsMetrics(ctx context.Context, namespace string) RouterMetricsSnapshot {
	podsOut, err := runKubectl(ctx, "-n", namespace, "get", "pods", "-l", "app.kubernetes.io/name=sandbox-router", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return RouterMetricsSnapshot{}
	}
	pods := strings.Fields(strings.TrimSpace(podsOut))
	if len(pods) == 0 {
		return RouterMetricsSnapshot{}
	}

	var total RouterMetricsSnapshot
	scrapedAny := false
	for _, pod := range pods {
		rawPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:9090/proxy/metrics", namespace, pod)
		metricsText, err := runKubectl(ctx, "get", "--raw", rawPath)
		if err != nil {
			continue
		}
		scrapedAny = true
		parsed := ParseRouterPrometheusText(metricsText)
		total.RequestsTotal += parsed.RequestsTotal
		total.UpstreamErrorsTotal += parsed.UpstreamErrorsTotal
		total.UpstreamRetriesTotal += parsed.UpstreamRetriesTotal
		total.AuthzAllowTotal += parsed.AuthzAllowTotal
		total.AuthzDenyTotal += parsed.AuthzDenyTotal
		total.InflightRequests += parsed.InflightRequests
	}
	total.Available = scrapedAny
	return total
}

// ParseRouterPrometheusText parses sandbox_router_* Prometheus text metrics into a RouterMetricsSnapshot.
func ParseRouterPrometheusText(metricsText string) RouterMetricsSnapshot {
	snap := RouterMetricsSnapshot{Available: true}
	scanner := bufio.NewScanner(strings.NewReader(metricsText))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		val, ok := parsePromLineValue(line)
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(line, "sandbox_router_requests_total"):
			snap.RequestsTotal += val
		case strings.HasPrefix(line, "sandbox_router_upstream_errors_total"):
			snap.UpstreamErrorsTotal += val
		case strings.HasPrefix(line, "sandbox_router_upstream_retries_total"):
			snap.UpstreamRetriesTotal += val
		case strings.HasPrefix(line, "sandbox_router_authz_decisions_total"):
			if strings.Contains(line, `decision="allow"`) {
				snap.AuthzAllowTotal += val
			} else if strings.Contains(line, `decision="deny"`) {
				snap.AuthzDenyTotal += val
			}
		case strings.HasPrefix(line, "sandbox_router_inflight_requests"):
			snap.InflightRequests += val
		}
	}
	return snap
}

func parsePromLineValue(line string) (float64, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, false
	}
	val, err := strconv.ParseFloat(fields[len(fields)-1], 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

func runKubectl(ctx context.Context, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "kubectl", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("kubectl %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
