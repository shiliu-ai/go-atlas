package errors

import (
	"errors"
	"fmt"
)

// Re-export standard errors functions for convenience.
var (
	Is     = errors.Is
	As     = errors.As
	Unwrap = errors.Unwrap
)

// Code represents a business error code.
type Code int

const (
	CodeOK              Code = 0
	CodeBadRequest      Code = 400
	CodeUnauthorized    Code = 401
	CodeForbidden       Code = 403
	CodeNotFound        Code = 404
	CodeConflict        Code = 409
	CodeTooManyRequests Code = 429
	CodeInternal        Code = 500
	CodeBadGateway      Code = 502
	CodeServiceUnavail  Code = 503
)

// Predefined sentinel errors for common cases.
var (
	ErrBadRequest      = New(CodeBadRequest, "bad request")
	ErrUnauthorized    = New(CodeUnauthorized, "unauthorized")
	ErrForbidden       = New(CodeForbidden, "forbidden")
	ErrNotFound        = New(CodeNotFound, "not found")
	ErrConflict        = New(CodeConflict, "conflict")
	ErrTooManyRequests = New(CodeTooManyRequests, "too many requests")
	ErrInternal        = New(CodeInternal, "internal error")
	ErrBadGateway      = New(CodeBadGateway, "bad gateway")
	ErrServiceUnavail  = New(CodeServiceUnavail, "service unavailable")
)

// Error is a structured error with code and message.
type Error struct {
	code       Code
	reason     string
	httpStatus int
	message    string
	msgKey     string
	msgArgs    []any
	details    any
	cause      error
}

// New creates an error with a business code and a plain message.
func New(code Code, message string) *Error {
	return &Error{code: code, message: message}
}

// NewT creates an error with a business code and an i18n message key.
// The message key is resolved to a localized string in the response layer.
func NewT(code Code, msgKey string, args ...any) *Error {
	return &Error{code: code, msgKey: msgKey, msgArgs: args}
}

// Wrap creates an error wrapping a cause, with a business code and a plain message.
func Wrap(code Code, message string, err error) *Error {
	return &Error{code: code, message: message, cause: err}
}

// WrapT creates an error wrapping a cause, with a business code and an i18n message key.
func WrapT(code Code, msgKey string, err error, args ...any) *Error {
	return &Error{code: code, msgKey: msgKey, msgArgs: args, cause: err}
}

func (e *Error) Error() string {
	msg := e.message
	if msg == "" {
		msg = "i18n:" + e.msgKey
	}
	codePart := fmt.Sprintf("%d", e.code)
	if e.reason != "" {
		codePart = fmt.Sprintf("%d:%s", e.code, e.reason)
	}
	if e.cause != nil {
		return fmt.Sprintf("[%s] %s: %v", codePart, msg, e.cause)
	}
	return fmt.Sprintf("[%s] %s", codePart, msg)
}

func (e *Error) Code() Code      { return e.code }
func (e *Error) Reason() string  { return e.reason }
func (e *Error) Message() string { return e.message }
func (e *Error) MsgKey() string  { return e.msgKey }
func (e *Error) MsgArgs() []any  { return e.msgArgs }
func (e *Error) HTTPStatus() int { return e.httpStatus }
func (e *Error) Details() any    { return e.details }
func (e *Error) Unwrap() error   { return e.cause }

// Is reports whether target matches this error by business code and optional
// reason. Matching against a category sentinel with no reason (e.g.
// ErrBadRequest) succeeds for any error sharing its code, while matching
// against a reason-scoped error requires both code and reason to match.
func (e *Error) Is(target error) bool {
	var t *Error
	if As(target, &t) {
		if e.code != t.code {
			return false
		}
		return t.reason == "" || e.reason == t.reason
	}
	return false
}

// WithReason returns a clone tagged with a machine-readable reason identifier
// (e.g. "CODE_EXPIRED", "EMAIL_TAKEN") so distinct errors sharing the same
// business code can be distinguished cleanly via errors.Is.
func (e *Error) WithReason(reason string) *Error {
	clone := *e
	clone.reason = reason
	return &clone
}

// WithHTTPStatus sets an explicit HTTP status code, overriding the default
// derivation from the business code.
func (e *Error) WithHTTPStatus(status int) *Error {
	clone := *e
	clone.httpStatus = status
	return &clone
}

// WithMessage returns a clone with the given plain message.
func (e *Error) WithMessage(msg string) *Error {
	clone := *e
	clone.message = msg
	clone.msgKey = ""
	clone.msgArgs = nil
	return &clone
}

// WithMsgKey returns a clone with the given i18n message key and optional args.
func (e *Error) WithMsgKey(key string, args ...any) *Error {
	clone := *e
	clone.message = ""
	clone.msgKey = key
	clone.msgArgs = args
	return &clone
}

// WithDetails returns a clone attaching structured client-visible metadata
// (for example, field-level validation errors or rate-limit quota context)
// that the response layer serializes into R.Data. Never attach internal stack
// traces or credentials here; wrap internal causes with Wrap/WrapT or WithCause
// instead.
func (e *Error) WithDetails(details any) *Error {
	clone := *e
	clone.details = details
	return &clone
}

// WithCause returns a clone wrapping err as the underlying cause while
// preserving the receiver's code, reason, message, msgKey, HTTP status, and
// details. Prefer this over Wrap when attaching a cause to a sentinel error
// that carries a Reason (so errors.Is against the sentinel keeps working).
func (e *Error) WithCause(err error) *Error {
	clone := *e
	clone.cause = err
	return &clone
}

// FromError extracts *Error from an error. Returns nil if not an *Error.
func FromError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if As(err, &e) {
		return e
	}
	return nil
}
