// Package clierr defines the closed v2 error code taxonomy, write-effect
// tracking, and effect-first exit code precedence per SPEC.md sections 4.7 & 5.
package clierr

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Code is the closed enumeration of machine-readable error codes.
type Code string

const (
	ValidationError   Code = "ValidationError"
	NotFoundError     Code = "NotFoundError"
	AmbiguousError    Code = "AmbiguousError"
	AuthError         Code = "AuthError"
	NetworkError      Code = "NetworkError"
	RateLimited       Code = "RateLimited"
	ConflictError     Code = "ConflictError"
	TimeoutError      Code = "TimeoutError"
	VerificationError Code = "VerificationError"
	GraphQLError      Code = "GraphQLError"
	InternalError     Code = "InternalError"
)

// Effect describes the confirmed remote mutation effect of a command.
type Effect string

const (
	EffectNone    Effect = "none"
	EffectApplied Effect = "applied"
	EffectUnknown Effect = "unknown"
)

// Error is a structured domain error rendered to JSON stdout (when in JSON
// mode) and human stderr diagnostics.
type Error struct {
	Code       Code
	Message    string
	Suggestion string
	Details    map[string]any
	Effect     Effect
	SignalCode int
	Cause      error
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Cause
}

func New(code Code, message, suggestion string) *Error {
	if suggestion == "" {
		suggestion = defaultSuggestion(code)
	}
	return &Error{
		Code:       code,
		Message:    message,
		Suggestion: suggestion,
		Effect:     EffectNone,
	}
}

func Wrap(code Code, message, suggestion string, cause error) *Error {
	e := New(code, message, suggestion)
	e.Cause = cause
	return e
}

func Validation(message, suggestion string) *Error {
	return New(ValidationError, message, suggestion)
}

func Auth(message, suggestion string) *Error {
	return New(AuthError, message, suggestion)
}

func NotFound(message, suggestion string) *Error {
	return New(NotFoundError, message, suggestion)
}

func Conflict(message, suggestion string) *Error {
	return New(ConflictError, message, suggestion)
}

func Network(message, suggestion string, cause error) *Error {
	return Wrap(NetworkError, message, suggestion, cause)
}

func Signal(code int, effect Effect) *Error {
	name := "SIGINT"
	if code == 143 {
		name = "SIGTERM"
	}
	return &Error{
		Code:       InternalError,
		Message:    fmt.Sprintf("Interrupted by %s.", name),
		Suggestion: "Inspect remote state before retrying if a write was in flight.",
		Effect:     normalizeEffect(effect),
		SignalCode: code,
	}
}

func (e *Error) WithEffect(effect Effect) *Error {
	e.Effect = normalizeEffect(effect)
	return e
}

func (e *Error) WithDetails(details map[string]any) *Error {
	e.Details = details
	return e
}

func normalizeEffect(effect Effect) Effect {
	switch effect {
	case EffectApplied, EffectUnknown:
		return effect
	default:
		return EffectNone
	}
}

// MergeEffect combines two effects keeping the highest-risk outcome
// (unknown > applied > none).
func MergeEffect(a, b Effect) Effect {
	if a == EffectUnknown || b == EffectUnknown {
		return EffectUnknown
	}
	if a == EffectApplied || b == EffectApplied {
		return EffectApplied
	}
	return EffectNone
}

// ExitCode applies effect-first precedence (SPEC.md section 5):
//  1. unknown -> 7 (even on timeout or signal)
//  2. applied -> 8
//  3. signal -> 130 / 143
//  4. effect == none -> code-specific status
func (e *Error) ExitCode() int {
	if e.SignalCode != 0 {
		return EffectExitCode(e.Effect, e.SignalCode)
	}
	return EffectExitCode(e.Effect, CodeExitStatus(e.Code))
}

// EffectExitCode applies SPEC §5: an unknown write effect exits 7, an applied
// one 8, and otherwise the caller's code stands.
func EffectExitCode(effect Effect, code int) int {
	switch normalizeEffect(effect) {
	case EffectUnknown:
		return 7
	case EffectApplied:
		return 8
	}
	return code
}

func CodeExitStatus(code Code) int {
	switch code {
	case ValidationError:
		return 2
	case NotFoundError, AmbiguousError:
		return 3
	case AuthError:
		return 4
	case NetworkError, RateLimited:
		return 5
	case ConflictError:
		return 6
	case VerificationError:
		return 8
	case TimeoutError:
		return 124
	default:
		return 1
	}
}

// ErrorPayload is the nested `error` object in the failure JSON envelope.
type ErrorPayload struct {
	Code       Code           `json:"code"`
	Message    string         `json:"message"`
	Suggestion string         `json:"suggestion"`
	Details    map[string]any `json:"details,omitempty"`
}

// Envelope is the canonical CLI failure JSON envelope (SPEC.md section 4.7).
type Envelope struct {
	OK     bool         `json:"ok"`
	Effect Effect       `json:"effect"`
	Error  ErrorPayload `json:"error"`
}

func (e *Error) Envelope() Envelope {
	suggestion := e.Suggestion
	if suggestion == "" {
		suggestion = defaultSuggestion(e.Code)
	}
	return Envelope{
		OK:     false,
		Effect: normalizeEffect(e.Effect),
		Error: ErrorPayload{
			Code:       e.Code,
			Message:    e.Message,
			Suggestion: suggestion,
			Details:    e.Details,
		},
	}
}

func (e *Error) FormatStderr(debug bool) string {
	msg := fmt.Sprintf("Error [%s] (effect=%s): %s\n", e.Code, normalizeEffect(e.Effect), e.Message)
	if e.Suggestion != "" {
		msg += fmt.Sprintf("Hint: %s\n", e.Suggestion)
	}
	if debug {
		if e.Cause != nil {
			msg += fmt.Sprintf("Debug: %v\n", e.Cause)
		}
		if len(e.Details) > 0 {
			if b, err := json.Marshal(e.Details); err == nil {
				msg += fmt.Sprintf("Debug details: %s\n", b)
			}
		}
	}
	return msg
}

// As converts any error into a *clierr.Error, preserving existing structured errors.
func As(err error) *Error {
	if err == nil {
		return nil
	}
	if ce, ok := errors.AsType[*Error](err); ok {
		return ce
	}
	return Wrap(InternalError, err.Error(), "", err)
}

func defaultSuggestion(code Code) string {
	switch code {
	case ValidationError:
		return "Check the command arguments with `--help`."
	case NotFoundError:
		return "Verify the identifier or UUID in the active workspace."
	case AmbiguousError:
		return "Pass a UUID or explicit `--type` flag to disambiguate."
	case AuthError:
		return "Set LINEAR_API_KEY, run `linear auth login`, or check LINEAR_CLIENT_SCOPE."
	case NetworkError:
		return "Verify connectivity and inspect remote state if a write was dispatched."
	case RateLimited:
		return "Wait for the rate limit window to reset and retry read operations."
	case ConflictError:
		return "Re-read the object with `--json` and retry with the latest token or basis."
	case TimeoutError:
		return "Retry with a larger `--timeout` after checking remote state for writes."
	case VerificationError:
		return "The mutation was confirmed; re-read the object to inspect its stored fields."
	default:
		return "Run with LINEAR_DEBUG=1 for additional diagnostic details."
	}
}
