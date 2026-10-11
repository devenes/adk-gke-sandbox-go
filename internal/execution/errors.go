package execution

import (
	"errors"
	"fmt"
)

// ErrorCategory classifies the failure stage of a sandbox code execution.
type ErrorCategory string

const (
	// CategoryValidation indicates invalid or oversized Go source code or arguments.
	CategoryValidation ErrorCategory = "validation"
	// CategoryProvisioning indicates a failure claiming or waiting for a sandbox from the warm pool.
	CategoryProvisioning ErrorCategory = "provisioning"
	// CategoryCompilation indicates `go build` failed inside the sandbox.
	CategoryCompilation ErrorCategory = "compilation"
	// CategoryExecution indicates a runtime failure or unexpected process execution failure.
	CategoryExecution ErrorCategory = "execution"
	// CategoryTimeout indicates the execution exceeded its configured deadline or context was canceled.
	CategoryTimeout ErrorCategory = "timeout"
	// CategoryOutputLimit indicates output exceeded configured safety bounds.
	CategoryOutputLimit ErrorCategory = "output_limit"
	// CategoryRouter indicates a transport or HTTP error communicating with the sandbox router or runtime.
	CategoryRouter ErrorCategory = "router"
	// CategoryCleanup indicates an error deleting the SandboxClaim or releasing sandbox resources.
	CategoryCleanup ErrorCategory = "cleanup"
)

// Error is a typed error carrying an ErrorCategory and optional underlying cause.
type Error struct {
	Category ErrorCategory
	Message  string
	Cause    error
}

// Error implements the standard error interface.
func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s error: %s: %v", e.Category, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s error: %s", e.Category, e.Message)
}

// Unwrap returns the underlying error cause.
func (e *Error) Unwrap() error {
	return e.Cause
}

// NewError creates a new typed execution Error.
func NewError(category ErrorCategory, message string, cause error) *Error {
	return &Error{
		Category: category,
		Message:  message,
		Cause:    cause,
	}
}

// CategoryOf extracts the ErrorCategory from an error, or returns CategoryExecution if unclassified.
func CategoryOf(err error) ErrorCategory {
	if err == nil {
		return ""
	}
	var execErr *Error
	if errors.As(err, &execErr) {
		return execErr.Category
	}
	return CategoryExecution
}
