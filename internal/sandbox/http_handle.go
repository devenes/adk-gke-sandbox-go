package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

// DirectHTTPHandle implements ClaimedSandbox against any HTTP endpoint speaking the Agent Sandbox
// runtime wire protocol (:8888). It is used for local no-cluster verification (`-mode=local-exec`)
// and wire-contract integration tests.
type DirectHTTPHandle struct {
	baseURL     string
	claimName   string
	sandboxName string
	httpClient  *http.Client
	onClose     func(ctx context.Context) error
}

// Compile-time check that *DirectHTTPHandle satisfies ClaimedSandbox.
var _ ClaimedSandbox = (*DirectHTTPHandle)(nil)

// NewDirectHTTPClaimFactory creates a ClaimFactory that connects to a local or in-process runtime HTTP server.
func NewDirectHTTPClaimFactory(baseURL string, httpClient *http.Client) ClaimFactory {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 65 * time.Second}
	}
	trimmed := strings.TrimRight(baseURL, "/")
	return func(ctx context.Context) (ClaimedSandbox, error) {
		h := &DirectHTTPHandle{
			baseURL:     trimmed,
			claimName:   "local-claim",
			sandboxName: "local-sandbox",
			httpClient:  httpClient,
		}
		if err := h.checkReady(ctx); err != nil {
			return nil, err
		}
		return h, nil
	}
}

func (h *DirectHTTPHandle) ClaimName() string   { return h.claimName }
func (h *DirectHTTPHandle) SandboxName() string { return h.sandboxName }

func (h *DirectHTTPHandle) checkReady(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+"/", nil)
	if err != nil {
		return err
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sandbox runtime at %s returned status %d", h.baseURL, resp.StatusCode)
	}
	return nil
}

func (h *DirectHTTPHandle) Close(ctx context.Context) error {
	if h.onClose != nil {
		return h.onClose(ctx)
	}
	return nil
}

func (h *DirectHTTPHandle) Run(ctx context.Context, command string, _ ...k8ssandbox.CallOption) (*k8ssandbox.ExecutionResult, error) {
	payload, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+"/execute", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("execute failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result k8ssandbox.ExecutionResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (h *DirectHTTPHandle) Write(ctx context.Context, path string, content []byte, _ ...k8ssandbox.CallOption) error {
	if strings.Contains(path, "/") {
		return fmt.Errorf("invalid filepath %q: Write only supports writing to the root directory", path)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return err
	}
	if _, err := part.Write(content); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+"/upload", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("upload failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}
