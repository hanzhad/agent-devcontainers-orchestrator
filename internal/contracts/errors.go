package contracts

import (
	"errors"
	"fmt"
	"strings"
)

// ErrorCode identifies structured failure classes across CLI, daemon IPC, and MCP.
type ErrorCode string

const (
	ErrSlotExceedsPoolRAM  ErrorCode = "ERR_SLOT_EXCEEDS_POOL_RAM"
	ErrSlotExceedsPoolCPU  ErrorCode = "ERR_SLOT_EXCEEDS_POOL_CPU"
	ErrConfigValidation    ErrorCode = "ERR_CONFIG_VALIDATION"
	ErrPaused              ErrorCode = "ERR_PAUSED"
	ErrQuotaExceeded       ErrorCode = "ERR_QUOTA_EXCEEDED"
	ErrSlotNotFound        ErrorCode = "ERR_SLOT_NOT_FOUND"
	ErrSlotBusy            ErrorCode = "ERR_SLOT_BUSY"
	ErrInvalidState        ErrorCode = "ERR_INVALID_STATE"
	ErrHolderForbidden     ErrorCode = "ERR_HOLDER_FORBIDDEN"
	ErrForeignSession      ErrorCode = "ERR_FOREIGN_SESSION"
	ErrLeaseTokenInvalid   ErrorCode = "ERR_LEASE_TOKEN_INVALID"
	ErrDirtyWorkspace      ErrorCode = "ERR_DIRTY_WORKSPACE"
	ErrUndeliveredCommits  ErrorCode = "ERR_UNDELIVERED_COMMITS"
	ErrAuthLocked          ErrorCode = "ERR_AUTH_LOCKED"
	ErrRAMLocked           ErrorCode = "ERR_RAM_LOCKED"
	ErrAuthFailed          ErrorCode = "ERR_AUTH_FAILED"
	ErrIdentityMissing     ErrorCode = "ERR_IDENTITY_MISSING"
	ErrIdentityMismatch    ErrorCode = "ERR_IDENTITY_MISMATCH"
	ErrIdentityDrift       ErrorCode = "ERR_IDENTITY_DRIFT"
	ErrDevcontainerMissing ErrorCode = "ERR_DEVCONTAINER_MISSING"
	ErrPathEscape          ErrorCode = "ERR_PATH_ESCAPE"
	ErrCASMismatch         ErrorCode = "ERR_CAS_MISMATCH"
	ErrReadOnlyRepo        ErrorCode = "ERR_READONLY_REPO"
	ErrTimeout             ErrorCode = "ERR_TIMEOUT"
	ErrCallerCancelled     ErrorCode = "ERR_CALLER_CANCELLED"
	ErrProjectNotFound     ErrorCode = "ERR_PROJECT_NOT_FOUND"
	ErrRefNotFound         ErrorCode = "ERR_REF_NOT_FOUND"
	ErrInvalidArgument     ErrorCode = "ERR_INVALID_ARGUMENT"
	ErrArchiveInvalid      ErrorCode = "ERR_ARCHIVE_INVALID"
	ErrEgressDenied        ErrorCode = "ERR_EGRESS_DENIED"
	ErrSSRFBlocked         ErrorCode = "ERR_SSRF_BLOCKED"
	ErrRestarting          ErrorCode = "ERR_RESTARTING"
	ErrInternal            ErrorCode = "ERR_INTERNAL"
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

// DefaultHint returns the default self-documenting remediation hint for known error codes.
func DefaultHint(code ErrorCode) string {
	switch code {
	case ErrDevcontainerMissing:
		return "Create .devcontainer/devcontainer.json (or run 'init'), or pass inline_json or devcontainer_files to acquire."
	case ErrRAMLocked:
		return "Run 'devcontainer-orchestrator auth-unlock --key <key>' (or add '--kind signing' for signing keys)."
	case ErrForeignSession:
		return "Use the owning session, coordinator root session, or run 'resume --slot <slot_id> --session <session_id> --takeover' to take over an idle slot."
	case ErrRestarting:
		return "Wait briefly and retry the request after the daemon completes its restart or quiesce window."
	case ErrRefNotFound:
		return "Verify the branch exists on origin or omit base_ref/ref to use the default branch."
	default:
		return ""
	}
}

func defaultRetryable(code ErrorCode) bool {
	return code == ErrRestarting
}

// NewError builds a new EngineError with the given code and message.
func NewError(code ErrorCode, message string) *EngineError {
	return &EngineError{
		Code:      code,
		Message:   message,
		Hint:      DefaultHint(code),
		Retryable: defaultRetryable(code),
	}
}

// WrapError wraps an underlying error into an EngineError.
func WrapError(code ErrorCode, message string, cause error) *EngineError {
	return &EngineError{
		Code:      code,
		Message:   message,
		Hint:      DefaultHint(code),
		Retryable: defaultRetryable(code),
		Cause:     cause,
	}
}

// NewDevcontainerMissingError constructs an ERR_DEVCONTAINER_MISSING error with a self-documenting remediation hint.
func NewDevcontainerMissingError(message string) *EngineError {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "no devcontainer.json configuration found"
	}
	return &EngineError{
		Code:    ErrDevcontainerMissing,
		Message: msg,
		Hint:    DefaultHint(ErrDevcontainerMissing),
	}
}

// NewRAMLockedError constructs an ERR_RAM_LOCKED error with key metadata and an exact auth-unlock remediation hint.
func NewRAMLockedError(key string, kind SecretKind, message string) *EngineError {
	trimmedKey := strings.TrimSpace(key)
	msg := strings.TrimSpace(message)
	if msg == "" {
		if trimmedKey != "" {
			msg = fmt.Sprintf("RAM secret %q is locked", trimmedKey)
		} else {
			msg = "RAM secret is locked"
		}
	}
	hint := DefaultHint(ErrRAMLocked)
	if trimmedKey != "" {
		if kind == SecretKindSigning {
			hint = fmt.Sprintf("Run 'devcontainer-orchestrator auth-unlock --key %s --kind signing'.", trimmedKey)
		} else {
			hint = fmt.Sprintf("Run 'devcontainer-orchestrator auth-unlock --key %s'.", trimmedKey)
		}
	}
	return &EngineError{
		Code:    ErrRAMLocked,
		Message: msg,
		Key:     trimmedKey,
		Hint:    hint,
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
