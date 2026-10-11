package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	stdruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// RunGoPrefix is the mandatory command prefix accepted by the sandbox runtime /execute endpoint
	// to compile and run a staged Go file without invoking a shell.
	RunGoPrefix = "run-go "

	// CompilationFailureMarker is prepended to stderr when `go build` fails inside the sandbox,
	// allowing the SDK adapter to classify compilation errors separately from runtime errors.
	CompilationFailureMarker = "[SANDBOX_COMPILATION_ERROR]\n"

	// ExecutableName is the predictable binary name produced inside the isolated temporary directory.
	ExecutableName = "sandbox-app"
)

// RunGoSpec describes a structured Go build-and-run operation inside the sandbox.
type RunGoSpec struct {
	StagedFile string        `json:"staged_file"`
	Args       []string      `json:"args,omitempty"`
	Timeout    time.Duration `json:"timeout,omitempty"`
}

// EncodeRunGoCommand encodes a RunGoSpec into a shell-free command string for `sb.Run`.
func EncodeRunGoCommand(spec RunGoSpec) (string, error) {
	if err := validateStagedFilename(spec.StagedFile); err != nil {
		return "", err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal RunGoSpec: %w", err)
	}
	return RunGoPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

// DecodeRunGoCommand decodes a command string prefixed with RunGoPrefix.
func DecodeRunGoCommand(command string) (RunGoSpec, bool, error) {
	if !strings.HasPrefix(command, RunGoPrefix) {
		return RunGoSpec{}, false, nil
	}
	encoded := strings.TrimSpace(strings.TrimPrefix(command, RunGoPrefix))
	if encoded == "" {
		return RunGoSpec{}, true, errors.New("empty run-go payload")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return RunGoSpec{}, true, fmt.Errorf("decode RunGoSpec base64: %w", err)
	}
	var spec RunGoSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return RunGoSpec{}, true, fmt.Errorf("unmarshal RunGoSpec JSON: %w", err)
	}
	if err := validateStagedFilename(spec.StagedFile); err != nil {
		return RunGoSpec{}, true, err
	}
	return spec, true, nil
}

func validateStagedFilename(name string) error {
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || name == "." || name == ".." {
		return fmt.Errorf("staged_file %q must be a plain filename without path separators", name)
	}
	if !strings.HasSuffix(name, ".go") {
		return fmt.Errorf("staged_file %q must have a .go extension", name)
	}
	return nil
}

// ExecOutput represents the JSON response returned by `POST /execute`.
type ExecOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// Config configures the in-sandbox Go runtime server and runner.
type Config struct {
	ListenAddr     string
	WorkspaceDir   string
	GoBinary       string
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	MaxUploadBytes int64
	MaxOutputBytes int
}

// DefaultConfig returns safe defaults for the in-sandbox runtime server.
func DefaultConfig() Config {
	goBin, err := exec.LookPath("go")
	if err != nil || goBin == "" {
		goBin = "/usr/local/go/bin/go"
	}
	return Config{
		ListenAddr:     ":8888",
		WorkspaceDir:   os.TempDir(),
		GoBinary:       goBin,
		DefaultTimeout: 15 * time.Second,
		MaxTimeout:     60 * time.Second,
		MaxUploadBytes: 64 * 1024, // 64 KiB
		MaxOutputBytes: 64 * 1024, // 64 KiB
	}
}

// Runner executes staged Go programs in isolated temporary directories.
type Runner struct {
	cfg Config
}

// NewRunner creates a Runner with the given Config.
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = os.TempDir()
	}
	if cfg.GoBinary == "" {
		cfg.GoBinary = DefaultConfig().GoBinary
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 15 * time.Second
	}
	if cfg.MaxTimeout <= 0 {
		cfg.MaxTimeout = 60 * time.Second
	}
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = 64 * 1024
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = 64 * 1024
	}
	if err := os.MkdirAll(cfg.WorkspaceDir, 0o700); err != nil {
		return nil, fmt.Errorf("create workspace dir: %w", err)
	}
	seedGoCacheIfPresent(resolveGoCacheDir(sharedGoCacheFallbackDir()))
	return &Runner{cfg: cfg}, nil
}

// RunGoStaged consumes a staged Go source file from WorkspaceDir, compiles it in a fresh isolated
// temporary directory without network access, runs the resulting binary, and removes all artifacts.
func (r *Runner) RunGoStaged(ctx context.Context, spec RunGoSpec) ExecOutput {
	if err := validateStagedFilename(spec.StagedFile); err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("invalid staged file: %v\n", err),
			ExitCode: 2,
		}
	}
	stagedPath, err := r.safeWorkspacePath(spec.StagedFile)
	if err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("invalid staged file path: %v\n", err),
			ExitCode: 2,
		}
	}
	// Always remove the staged file as soon as it is read.
	sourceBytes, err := os.ReadFile(stagedPath)
	_ = os.Remove(stagedPath)
	if err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("failed to read staged source file: %v\n", err),
			ExitCode: 2,
		}
	}

	return r.CompileAndRunSource(ctx, sourceBytes, spec.Args, spec.Timeout)
}

// CompileAndRunSource compiles and executes a standalone Go program inside a fresh isolated directory.
func (r *Runner) CompileAndRunSource(ctx context.Context, source []byte, args []string, requestedTimeout time.Duration) ExecOutput {
	if int64(len(source)) > r.cfg.MaxUploadBytes {
		return ExecOutput{
			Stderr:   fmt.Sprintf("source size (%d bytes) exceeds maximum allowed (%d bytes)\n", len(source), r.cfg.MaxUploadBytes),
			ExitCode: 2,
		}
	}
	if len(args) > 16 {
		return ExecOutput{
			Stderr:   fmt.Sprintf("argument count (%d) exceeds maximum allowed (16)\n", len(args)),
			ExitCode: 2,
		}
	}

	// Defense-in-depth AST check inside the runtime: verify `package main` before invoking `go build`.
	fset := token.NewFileSet()
	fileAST, parseErr := parser.ParseFile(fset, "main.go", source, parser.PackageClauseOnly)
	if parseErr != nil {
		return ExecOutput{
			Stderr:   CompilationFailureMarker + fmt.Sprintf("invalid Go syntax: %v\n", parseErr),
			ExitCode: 2,
		}
	}
	if fileAST.Name == nil || fileAST.Name.Name != "main" {
		pkgName := ""
		if fileAST.Name != nil {
			pkgName = fileAST.Name.Name
		}
		return ExecOutput{
			Stderr:   CompilationFailureMarker + fmt.Sprintf("Go program must declare package main (got %q)\n", pkgName),
			ExitCode: 2,
		}
	}

	timeout := requestedTimeout
	if timeout <= 0 {
		timeout = r.cfg.DefaultTimeout
	}
	if timeout > r.cfg.MaxTimeout {
		timeout = r.cfg.MaxTimeout
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Create an isolated per-execution directory so concurrent runs never share state.
	execDir, err := os.MkdirTemp(r.cfg.WorkspaceDir, "sandbox-exec-*")
	if err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("failed to create isolated execution directory: %v\n", err),
			ExitCode: 1,
		}
	}
	defer func() {
		_ = os.RemoveAll(execDir)
	}()

	buildDir := filepath.Join(execDir, "build")
	runDir := filepath.Join(execDir, "run")
	cacheDir := filepath.Join(execDir, "gocache")
	tmpDir := filepath.Join(execDir, "tmp")
	for _, dir := range []string{buildDir, runDir, cacheDir, tmpDir} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return ExecOutput{
				Stderr:   fmt.Sprintf("failed to prepare isolated directory: %v\n", mkErr),
				ExitCode: 1,
			}
		}
	}

	goModContent := "module sandboxexec\n\ngo 1.26\n"
	if err := os.WriteFile(filepath.Join(buildDir, "go.mod"), []byte(goModContent), 0o600); err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("failed to write go.mod: %v\n", err),
			ExitCode: 1,
		}
	}
	mainFile := filepath.Join(buildDir, "main.go")
	if err := os.WriteFile(mainFile, source, 0o600); err != nil {
		return ExecOutput{
			Stderr:   fmt.Sprintf("failed to write main.go: %v\n", err),
			ExitCode: 1,
		}
	}

	binPath := filepath.Join(runDir, ExecutableName)
	buildEnv := r.isolatedEnv(execDir, cacheDir, tmpDir)

	// Step 1: Compile with CGO disabled and module proxy disabled.
	buildOut := r.runProcess(
		execCtx,
		buildDir,
		buildEnv,
		r.cfg.GoBinary,
		"build",
		"-trimpath",
		"-mod=readonly",
		"-o",
		binPath,
		"main.go",
	)
	if buildOut.ExitCode != 0 {
		stderr := buildOut.Stderr
		if buildOut.Stdout != "" {
			stderr = buildOut.Stdout + "\n" + stderr
		}
		return ExecOutput{
			Stdout:   "",
			Stderr:   CompilationFailureMarker + strings.TrimSpace(stderr) + "\n",
			ExitCode: buildOut.ExitCode,
		}
	}

	// Remove source code before running the untrusted binary.
	_ = os.RemoveAll(buildDir)

	// Step 2: Execute compiled binary inside runDir with minimal environment.
	runEnv := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + runDir,
		"TMPDIR=" + tmpDir,
	}
	return r.runProcess(execCtx, runDir, runEnv, binPath, args...)
}

func (r *Runner) isolatedEnv(homeDir, cacheDir, tmpDir string) []string {
	goBinDir := filepath.Dir(r.cfg.GoBinary)
	pathVal := goBinDir + ":/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	goCache := resolveGoCacheDir(cacheDir)
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"GOCACHE=" + goCache,
		"GOPATH=" + filepath.Join(homeDir, "gopath"),
		"GOPROXY=off",
		"GONOSUMDB=*",
		"GOTOOLCHAIN=local",
		"CGO_ENABLED=0",
		"GOOS=" + stdruntime.GOOS,
		"GOARCH=" + stdruntime.GOARCH,
	}
	if goRoot := os.Getenv("GOROOT"); goRoot != "" {
		env = append(env, "GOROOT="+goRoot)
	}
	return env
}

func sharedGoCacheFallbackDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("adk-sandbox-gocache-%s-%s", stdruntime.GOOS, stdruntime.GOARCH))
}

func resolveGoCacheDir(fallback string) string {
	if envCache := os.Getenv("GOCACHE"); envCache != "" {
		return envCache
	}
	if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
		candidate := filepath.Join(userCache, "go-build")
		if err := os.MkdirAll(candidate, 0o700); err == nil {
			return candidate
		}
	}
	shared := sharedGoCacheFallbackDir()
	if err := os.MkdirAll(shared, 0o700); err == nil {
		return shared
	}
	return fallback
}

const (
	// PrewarmedGoCacheSeedDir is the container directory holding pre-compiled stdlib Go cache artifacts.
	PrewarmedGoCacheSeedDir = "/usr/local/share/gocache-seed"

	// GoCacheSeedPlatformFile records "<GOOS>/<GOARCH> <goversion>" inside PrewarmedGoCacheSeedDir
	// so cached standard-library artifacts are never copied or reused across incompatible architectures.
	GoCacheSeedPlatformFile = ".seed-platform"

	// GoCacheSeededMarkerFile records "<GOOS>/<GOARCH> <goversion>" inside a target GOCACHE directory.
	GoCacheSeededMarkerFile = ".seeded"
)

// ExpectedGoCachePlatformStamp returns the canonical "<GOOS>/<GOARCH> <goversion>" stamp.
func ExpectedGoCachePlatformStamp(goos, goarch, goVersion string) string {
	return fmt.Sprintf("%s/%s %s", strings.TrimSpace(goos), strings.TrimSpace(goarch), strings.TrimSpace(goVersion))
}

// ValidateGoCacheSeedDir verifies that if seedDir exists, it contains a .seed-platform stamp matching
// the target GOOS, GOARCH, and Go toolchain version.
func ValidateGoCacheSeedDir(seedDir, goos, goarch, goVersion string) error {
	if strings.TrimSpace(seedDir) == "" {
		return nil
	}
	info, err := os.Stat(seedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat gocache seed dir %q: %w", seedDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("gocache seed path %q is not a directory", seedDir)
	}
	stampPath := filepath.Join(seedDir, GoCacheSeedPlatformFile)
	raw, err := os.ReadFile(stampPath)
	if err != nil {
		return fmt.Errorf("read gocache seed platform file %q: %w", stampPath, err)
	}
	got := strings.TrimSpace(string(raw))
	want := ExpectedGoCachePlatformStamp(goos, goarch, goVersion)
	if got != want {
		return fmt.Errorf("incompatible gocache seed platform in %q: got %q, want %q", stampPath, got, want)
	}
	return nil
}

// VerifyGoToolchainPlatform executes `<goBinary> env GOOS GOARCH GOVERSION` and confirms the compiler
// binary runs on the active host/container architecture and targets the expected GOOS and GOARCH.
func VerifyGoToolchainPlatform(goBinary, wantOS, wantArch string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBinary, "env", "GOOS", "GOARCH", "GOVERSION")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("execute %q env: %w (output: %s)", goBinary, err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return fmt.Errorf("unexpected %q env output: %q", goBinary, strings.TrimSpace(string(out)))
	}
	gotOS := strings.TrimSpace(lines[0])
	gotArch := strings.TrimSpace(lines[1])
	if gotOS != wantOS || gotArch != wantArch {
		return fmt.Errorf("go toolchain target %s/%s does not match runtime platform %s/%s", gotOS, gotArch, wantOS, wantArch)
	}
	return nil
}

// SeedGoCacheDir copies pre-compiled stdlib artifacts from seedDir into targetDir only when seedDir's
// .seed-platform stamp matches goos, goarch, and goVersion. If targetDir contains a stale .seeded marker
// from a different OS/architecture or Go version, existing entries in targetDir are purged first.
func SeedGoCacheDir(seedDir, targetDir, goos, goarch, goVersion string) (bool, error) {
	if strings.TrimSpace(targetDir) == "" {
		return false, nil
	}
	expectedStamp := ExpectedGoCachePlatformStamp(goos, goarch, goVersion)
	marker := filepath.Join(targetDir, GoCacheSeededMarkerFile)
	if rawMarker, err := os.ReadFile(marker); err == nil {
		if strings.TrimSpace(string(rawMarker)) == expectedStamp {
			return true, nil
		}
		// Existing targetDir was seeded for a different OS/architecture or Go version; purge it.
		if err := clearDirectoryEntries(targetDir); err != nil {
			return false, fmt.Errorf("purge incompatible gocache dir %q: %w", targetDir, err)
		}
	}

	if strings.TrimSpace(seedDir) == "" {
		return false, nil
	}
	info, err := os.Stat(seedDir)
	if err != nil || !info.IsDir() {
		return false, nil
	}
	if err := ValidateGoCacheSeedDir(seedDir, goos, goarch, goVersion); err != nil {
		return false, err
	}
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return false, fmt.Errorf("create gocache target dir %q: %w", targetDir, err)
	}

	walkErr := filepath.WalkDir(seedDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(seedDir, path)
		if err != nil || rel == "." || rel == GoCacheSeedPlatformFile {
			return nil
		}
		dst := filepath.Join(targetDir, rel)
		if d.IsDir() {
			_ = os.MkdirAll(dst, 0o700)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, err := os.Stat(dst); err == nil {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		_ = os.WriteFile(dst, data, 0o600)
		return nil
	})
	if walkErr != nil {
		return false, walkErr
	}
	if err := os.WriteFile(marker, []byte(expectedStamp+"\n"), 0o600); err != nil {
		return false, fmt.Errorf("write gocache marker %q: %w", marker, err)
	}
	return true, nil
}

func clearDirectoryEntries(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func seedGoCacheIfPresent(targetDir string) {
	_, _ = SeedGoCacheDir(PrewarmedGoCacheSeedDir, targetDir, stdruntime.GOOS, stdruntime.GOARCH, stdruntime.Version())
}

func (r *Runner) runProcess(ctx context.Context, dir string, env []string, name string, args ...string) ExecOutput {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			// Kill the entire process group so child processes cannot outlive the context.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			return cmd.Process.Kill()
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 2 * time.Second

	stdoutBuf := newBoundedBuffer(r.cfg.MaxOutputBytes)
	stderrBuf := newBoundedBuffer(r.cfg.MaxOutputBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			exitCode = 124
			_, _ = stderrBuf.Write([]byte("\nprocess terminated: execution timeout exceeded\n"))
		} else {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
				_, _ = fmt.Fprintf(stderrBuf, "\nprocess execution failed: %v\n", err)
			}
		}
	}

	return ExecOutput{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
	}
}

func (r *Runner) safeWorkspacePath(rel string) (string, error) {
	if strings.ContainsRune(rel, '\x00') {
		return "", errors.New("path must not contain null bytes")
	}
	cleaned := filepath.Clean(rel)
	if cleaned == "." || cleaned == "/" || strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	baseRoot, err := filepath.Abs(r.cfg.WorkspaceDir)
	if err != nil {
		return "", err
	}
	target, err := filepath.Abs(filepath.Join(baseRoot, cleaned))
	if err != nil {
		return "", err
	}
	if target != baseRoot && !strings.HasPrefix(target, baseRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	return target, nil
}

type boundedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{maxBytes: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	totalLen := len(p)
	remaining := b.maxBytes - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return totalLen, nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return totalLen, nil
	}
	_, _ = b.buf.Write(p)
	return totalLen, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return b.buf.String() + "\n... [output truncated]"
	}
	return b.buf.String()
}
