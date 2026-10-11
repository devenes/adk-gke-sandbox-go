package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Server implements the HTTP :8888 wire contract expected by sigs.k8s.io/agent-sandbox/clients/go/sandbox
// (RuntimeLegacyPython) and the Agent Sandbox Router.
type Server struct {
	cfg    Config
	runner *Runner
	logger *slog.Logger
	mux    *http.ServeMux
}

// NewServer constructs a new in-sandbox HTTP runtime Server.
func NewServer(cfg Config, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	runner, err := NewRunner(cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:    runner.cfg,
		runner: runner,
		logger: logger,
		mux:    http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

// Handler returns the HTTP handler for the runtime server.
// It intercepts /download/, /list/, and /exists/ before ServeMux path normalization
// because the upstream Agent Sandbox Go SDK encodes "." as "%2E" and disables HTTP redirects
// (CheckRedirect: http.ErrUseLastResponse).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			escapedPath := r.URL.EscapedPath()
			switch {
			case strings.HasPrefix(escapedPath, "/download/"):
				s.handleDownload(w, r)
				return
			case strings.HasPrefix(escapedPath, "/list/"):
				s.handleList(w, r)
				return
			case strings.HasPrefix(escapedPath, "/exists/"):
				s.handleExists(w, r)
				return
			}
		}
		s.mux.ServeHTTP(w, r)
	})
}

// Runner returns the underlying Runner.
func (s *Server) Runner() *Runner {
	return s.runner
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleHealth)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("POST /upload", s.handleUpload)
	s.mux.HandleFunc("POST /execute", s.handleExecute)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	maxBody := s.cfg.MaxUploadBytes + 16*1024 // allow multipart headers overhead
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	if err := r.ParseMultipartForm(maxBody); err != nil {
		http.Error(w, fmt.Sprintf("invalid or oversized multipart upload: %v", err), http.StatusRequestEntityTooLarge)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, fmt.Sprintf("missing form file field: %v", err), http.StatusBadRequest)
		return
	}
	defer func() {
		_ = file.Close()
	}()

	filename := header.Filename
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || filename == "" || filename == "." || filename == ".." {
		http.Error(w, "invalid upload filename: path separators are not permitted", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(filename, ".go") {
		http.Error(w, "invalid upload filename: only .go source files are permitted", http.StatusBadRequest)
		return
	}

	targetPath, err := s.runner.safeWorkspacePath(filename)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	data, err := io.ReadAll(io.LimitReader(file, s.cfg.MaxUploadBytes+1))
	if err != nil {
		http.Error(w, fmt.Sprintf("read uploaded file: %v", err), http.StatusBadRequest)
		return
	}
	if int64(len(data)) > s.cfg.MaxUploadBytes {
		http.Error(w, fmt.Sprintf("uploaded file exceeds limit of %d bytes", s.cfg.MaxUploadBytes), http.StatusRequestEntityTooLarge)
		return
	}

	if err := os.WriteFile(targetPath, data, 0o600); err != nil {
		http.Error(w, fmt.Sprintf("write file: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"uploaded"}`))
}

type executeRequest struct {
	Command string `json:"command"`
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadBytes+16*1024)
	var req executeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		http.Error(w, "command must not be empty", http.StatusBadRequest)
		return
	}

	spec, isRunGo, err := DecodeRunGoCommand(req.Command)
	if !isRunGo {
		http.Error(w, "arbitrary shell commands are prohibited; only structured run-go execution is permitted", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid run-go command: %v", err), http.StatusBadRequest)
		return
	}

	out := s.runner.RunGoStaged(r.Context(), spec)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	relPath, err := extractEscapedSuffix(r, "/download/")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target, err := s.runner.safeWorkspacePath(relPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		http.Error(w, statErr.Error(), http.StatusInternalServerError)
		return
	}
	if info.IsDir() {
		http.Error(w, "cannot download a directory", http.StatusBadRequest)
		return
	}
	if info.Size() > s.cfg.MaxUploadBytes {
		http.Error(w, "file exceeds maximum download size", http.StatusRequestEntityTooLarge)
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type listEntry struct {
	Name    string  `json:"name"`
	Size    int64   `json:"size"`
	Type    string  `json:"type"`
	ModTime float64 `json:"mod_time"`
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	relPath, err := extractEscapedSuffix(r, "/list/")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target := s.cfg.WorkspaceDir
	if relPath != "" && relPath != "." {
		target, err = s.runner.safeWorkspacePath(relPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "directory not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := make([]listEntry, 0, len(entries))
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		entryType := "file"
		if entry.IsDir() {
			entryType = "directory"
		}
		resp = append(resp, listEntry{
			Name:    entry.Name(),
			Size:    info.Size(),
			Type:    entryType,
			ModTime: float64(info.ModTime().UnixNano()) / 1e9,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleExists(w http.ResponseWriter, r *http.Request) {
	relPath, err := extractEscapedSuffix(r, "/exists/")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target := s.cfg.WorkspaceDir
	if relPath != "" && relPath != "." {
		target, err = s.runner.safeWorkspacePath(relPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	_, statErr := os.Stat(target)
	exists := statErr == nil

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"exists": exists})
}

func extractEscapedSuffix(r *http.Request, prefix string) (string, error) {
	rawPath := r.URL.EscapedPath()
	if !strings.HasPrefix(rawPath, prefix) {
		return "", fmt.Errorf("unexpected path %q", rawPath)
	}
	escaped := strings.TrimPrefix(rawPath, prefix)
	if escaped == "" {
		return ".", nil
	}
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return "", fmt.Errorf("invalid percent-encoding: %w", err)
	}
	if strings.ContainsRune(decoded, '\x00') {
		return "", errors.New("path must not contain null bytes")
	}
	if decoded == "." {
		return ".", nil
	}
	if decoded == ".." || strings.HasPrefix(decoded, "../") || strings.Contains(decoded, "/../") || strings.HasSuffix(decoded, "/..") || filepath.IsAbs(decoded) {
		return "", fmt.Errorf("path %q escapes workspace root", decoded)
	}
	return filepath.Clean(decoded), nil
}
