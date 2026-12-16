package response

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/trace"

	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/i18n"
	"github.com/shiliu-ai/go-atlas/aether/log"
)

// R is the unified API response structure.
type R struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
	TraceID string `json:"trace_id,omitempty"`
}

// NewR constructs a unified API response with trace ID extracted from the request context.
func NewR(c *gin.Context, code int, message string, data any) R {
	return R{
		Code:    code,
		Message: message,
		Data:    data,
		TraceID: traceIDFromContext(c.Request.Context()),
	}
}

// OK sends a success response.
func OK(c *gin.Context, data any) {
	msg := i18n.T(c.Request.Context(), i18n.MsgOK)
	c.JSON(http.StatusOK, NewR(c, 0, msg, data))
}

const managedLoggingKey = "_atlas_managed_logging"

// MarkManagedLogging marks the gin.Context as having its request error logging
// handled by an outer access-logging middleware (e.g. Atlas's loggingMiddleware).
// When marked, Err attaches errors via c.Error(err) and lets the middleware emit
// a single consolidated log entry instead of logging twice per failed request.
func MarkManagedLogging(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(managedLoggingKey, true)
}

func isManagedLogging(c *gin.Context) bool {
	if c == nil {
		return false
	}
	v, ok := c.Get(managedLoggingKey)
	if !ok {
		return false
	}
	managed, _ := v.(bool)
	return managed
}

// Err sends an error response derived from an error.
func Err(c *gin.Context, err error) {
	managed := isManagedLogging(c)
	if err != nil {
		_ = c.Error(err)
	}
	if e := errors.FromError(err); e != nil {
		msg := e.Message()
		if key := e.MsgKey(); key != "" {
			msg = i18n.T(c.Request.Context(), key, e.MsgArgs()...)
		}
		status := e.HTTPStatus()
		if status == 0 {
			status = codeToHTTPStatus(e.Code())
		}
		if !managed {
			if status >= 500 {
				log.Error(c.Request.Context(), "server error", log.F("code", e.Code()), log.F("error", err))
			} else if status >= 400 {
				log.Warn(c.Request.Context(), "client error", log.F("code", e.Code()), log.F("error", err))
			}
		}
		c.JSON(status, NewR(c, int(e.Code()), msg, e.Details()))
		return
	}
	if !managed {
		log.Error(c.Request.Context(), "unhandled error", log.F("error", err))
	}
	msg := i18n.T(c.Request.Context(), i18n.MsgInternalError)
	c.JSON(http.StatusInternalServerError, NewR(c, int(errors.CodeInternal), msg, nil))
}

// AbortErr sends an error response and aborts the Gin handler chain.
// Use this in middleware (e.g. authentication) where subsequent handlers must not run.
func AbortErr(c *gin.Context, err error) {
	Err(c, err)
	c.Abort()
}

// Fail sends an error response with a business error code and message.
func Fail(c *gin.Context, code errors.Code, message string) {
	Err(c, errors.New(code, message))
}

// FailT sends an error response with a translated message key.
// The key is looked up in the i18n bundle using the request's locale.
func FailT(c *gin.Context, code errors.Code, key string, args ...any) {
	Err(c, errors.NewT(code, key, args...))
}

var codeHTTPStatus = map[errors.Code]int{
	errors.CodeBadRequest:      http.StatusBadRequest,
	errors.CodeUnauthorized:    http.StatusUnauthorized,
	errors.CodeForbidden:       http.StatusForbidden,
	errors.CodeNotFound:        http.StatusNotFound,
	errors.CodeConflict:        http.StatusConflict,
	errors.CodeTooManyRequests: http.StatusTooManyRequests,
	errors.CodeInternal:        http.StatusInternalServerError,
	errors.CodeBadGateway:      http.StatusBadGateway,
	errors.CodeServiceUnavail:  http.StatusServiceUnavailable,
}

// traceIDFromContext extracts the trace ID string from the current span.
// Inlined here to avoid an import cycle with pillar/tracing.
func traceIDFromContext(ctx context.Context) string {
	span := trace.SpanFromContext(ctx)
	if !span.SpanContext().HasTraceID() {
		return ""
	}
	return span.SpanContext().TraceID().String()
}

func codeToHTTPStatus(code errors.Code) int {
	if status, ok := codeHTTPStatus[code]; ok {
		return status
	}
	// Unmapped codes in the standard HTTP error range are used directly as HTTP status.
	if c := int(code); c >= 400 && c <= 599 {
		return c
	}
	// Custom business codes (e.g. 100001) return HTTP 200;
	// the business error is communicated via the "code" field in the response body.
	return http.StatusOK
}
