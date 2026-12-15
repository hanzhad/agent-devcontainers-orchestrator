package contracts

import (
	"errors"
	"fmt"
)

// ErrorCode identifies structured failure classes across CLI, daemon IPC, and MCP.
type ErrorCode string

const (
	ErrSlotExceedsPoolRAM ErrorCode = "ERR_SLOT_EXCEEDS_POOL_RAM"
	ErrSlotExceedsPoolCPU ErrorCode = "ERR_SLOT_EXCEEDS_POOL_CPU"
	ErrConfigValidation   ErrorCode = "ERR_CONFIG_VALIDATION"
	ErrPaused             ErrorCode = "ERR_PAUSED"
	ErrQuotaExceeded      ErrorCode = "ERR_QUOTA_EXCEEDED"
	ErrSlotNotFound       ErrorCode = "ERR_SLOT_NOT_FOUND"
	ErrSlotBusy           ErrorCode = "ERR_SLOT_BUSY"
	ErrInvalidState       ErrorCode = "ERR_INVALID_STATE"
	ErrHolderForbidden    ErrorCode = "ERR_HOLDER_FORBIDDEN"
	ErrLeaseTokenInvalid  ErrorCode = "ERR_LEASE_TOKEN_INVALID"
	ErrDirtyWorkspace     ErrorCode = "ERR_DIRTY_WORKSPACE"
	ErrUndeliveredCommits ErrorCode = "ERR_UNDELIVERED_COMMITS"
	ErrAuthLocked         ErrorCode = "ERR_AUTH_LOCKED"
	ErrAuthFailed         ErrorCode = "ERR_AUTH_FAILED"
	ErrIdentityMissing    ErrorCode = "ERR_IDENTITY_MISSING"
	ErrPathEscape         ErrorCode = "ERR_PATH_ESCAPE"
	ErrCASMismatch        ErrorCode = "ERR_CAS_MISMATCH"
	ErrReadOnlyRepo       ErrorCode = "ERR_READONLY_REPO"
	ErrTimeout            ErrorCode = "ERR_TIMEOUT"
	ErrCallerCancelled    ErrorCode = "ERR_CALLER_CANCELLED"
	ErrProjectNotFound    ErrorCode = "ERR_PROJECT_NOT_FOUND"
	ErrInvalidArgument    ErrorCode = "ERR_INVALID_ARGUMENT"
	ErrArchiveInvalid     ErrorCode = "ERR_ARCHIVE_INVALID"
	ErrEgressDenied       ErrorCode = "ERR_EGRESS_DENIED"
	ErrSSRFBlocked        ErrorCode = "ERR_SSRF_BLOCKED"
	ErrInternal           ErrorCode = "ERR_INTERNAL"
)

// EngineError carries machine-readable error metadata and actionable next-step hints.
type EngineError struct {
	Code      ErrorCode `json:"code"`
	Message   string    `json:"message"`
	File      string    `json:"file,omitempty"`
	Line      int       `json:"line,omitempty"`
	Key       string    `json:"key,omitempty"`
	Hint      string    `json:"hint,omitempty"`
	Retryable bool      `json:"retryable,omitempty"`
	Cause     error     `json:"-"`
}

func (e *EngineError) Error() string {
	if e == nil {
		return ""
	}
	if e.File != "" && e.Line > 0 {
		return fmt.Sprintf("%s (%s:%d): %s", e.Code, e.File, e.Line, e.Message)
	}
	if e.File != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.File, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *EngineError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NewError builds a new EngineError with the given code and message.
func NewError(code ErrorCode, message string) *EngineError {
	return &EngineError{
		Code:    code,
		Message: message,
	}
}

// WrapError wraps an underlying error into an EngineError.
func WrapError(code ErrorCode, message string, cause error) *EngineError {
	return &EngineError{
		Code:    code,
		Message: message,
		Cause:   cause,
	}
}

// WithLocation attaches file, line, and key context to an EngineError.
func (e *EngineError) WithLocation(file string, line int, key string) *EngineError {
	e.File = file
	e.Line = line
	e.Key = key
	return e
}

// WithHint attaches an actionable remediation hint to an EngineError.
func (e *EngineError) WithHint(hint string) *EngineError {
	e.Hint = hint
	return e
}

// WithRetryable marks whether the caller can safely retry the operation.
func (e *EngineError) WithRetryable(retryable bool) *EngineError {
	e.Retryable = retryable
	return e
}

// AsEngineError extracts an EngineError from err if present.
func AsEngineError(err error) (*EngineError, bool) {
	if err == nil {
		return nil, false
	}
	var ee *EngineError
	if errors.As(err, &ee) {
		return ee, true
	}
	return nil, false
}

// IsCode checks whether err or any wrapped error has the specified ErrorCode.
func IsCode(err error, code ErrorCode) bool {
	ee, ok := AsEngineError(err)
	return ok && ee.Code == code
}