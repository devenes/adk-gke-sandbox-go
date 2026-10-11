package execution_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
)

type fakeExecutor struct {
	fn     func(ctx context.Context, req execution.Request) (execution.Result, error)
	closed bool
}

func (f *fakeExecutor) Execute(ctx context.Context, req execution.Request) (execution.Result, error) {
	if f.fn != nil {
		return f.fn(ctx, req)
	}
	return execution.Result{Stdout: "ok\n", ExitCode: 0, Stage: execution.StageRun}, nil
}

func (f *fakeExecutor) Close() error {
	f.closed = true
	return nil
}

func TestValidateRequest(t *testing.T) {
	policy := execution.DefaultPolicy()
	policy.MaxSourceBytes = 256

	tests := []struct {
		name    string
		req     execution.Request
		wantErr bool
		wantCat execution.ErrorCategory
	}{
		{
			name: "valid main package",
			req: execution.Request{
				Source: "package main\nfunc main() {}\n",
				Args:   []string{"--flag", "value"},
			},
			wantErr: false,
		},
		{
			name:    "empty source",
			req:     execution.Request{Source: "   \n\t "},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
		{
			name:    "oversized source",
			req:     execution.Request{Source: "package main\n//" + strings.Repeat("a", 300)},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
		{
			name:    "null byte in source",
			req:     execution.Request{Source: "package main\nfunc main() { _ = \"\x00\" }"},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
		{
			name:    "non-main package",
			req:     execution.Request{Source: "package foo\nfunc Bar() {}\n"},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
		{
			name:    "invalid syntax in package header",
			req:     execution.Request{Source: "not a go file"},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
		{
			name: "too many arguments",
			req: execution.Request{
				Source: "package main\nfunc main() {}\n",
				Args:   make([]string, 20),
			},
			wantErr: true,
			wantCat: execution.CategoryValidation,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := policy.ValidateRequest(tc.req)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if got := execution.CategoryOf(err); got != tc.wantCat {
					t.Fatalf("category = %q, want %q (err=%v)", got, tc.wantCat, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestServiceTruncatesOversizedOutput(t *testing.T) {
	policy := execution.DefaultPolicy()
	policy.MaxOutputBytes = 64

	fake := &fakeExecutor{
		fn: func(_ context.Context, _ execution.Request) (execution.Result, error) {
			return execution.Result{
				Stdout:      strings.Repeat("x", 200),
				Stderr:      strings.Repeat("e", 100),
				ExitCode:    0,
				Stage:       execution.StageRun,
				ClaimName:   "claim-123",
				SandboxName: "sandbox-123",
			}, nil
		},
	}

	svc, err := execution.NewService(fake, policy, metrics.NewRecorder(nil), nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	res, err := svc.Execute(context.Background(), execution.Request{
		Source: "package main\nfunc main() {}\n",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if !res.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if len(res.Stdout) > policy.MaxOutputBytes {
		t.Fatalf("len(Stdout) = %d, exceeds MaxOutputBytes %d", len(res.Stdout), policy.MaxOutputBytes)
	}
	if !strings.HasSuffix(res.Stdout, "... [output truncated]") {
		t.Fatalf("Stdout missing truncation suffix: %q", res.Stdout)
	}
}

func TestServiceEnforcesTimeout(t *testing.T) {
	policy := execution.DefaultPolicy()
	policy.DefaultTimeout = 40 * time.Millisecond
	policy.MaxTimeout = 100 * time.Millisecond

	fake := &fakeExecutor{
		fn: func(ctx context.Context, _ execution.Request) (execution.Result, error) {
			<-ctx.Done()
			return execution.Result{ExitCode: 124, Stage: execution.StageRun}, ctx.Err()
		},
	}

	svc, err := execution.NewService(fake, policy, nil, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	_, err = svc.Execute(context.Background(), execution.Request{
		Source:  "package main\nfunc main() {}\n",
		Timeout: 5 * time.Second, // should be clamped to MaxTimeout (100ms)
	})
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if got := execution.CategoryOf(err); got != execution.CategoryTimeout {
		t.Fatalf("CategoryOf(err) = %q, want %q", got, execution.CategoryTimeout)
	}
}
