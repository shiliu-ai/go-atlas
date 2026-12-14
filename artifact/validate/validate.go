package validate

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"

	"github.com/shiliu-ai/go-atlas/aether/errors"
	"github.com/shiliu-ai/go-atlas/aether/i18n"
	"github.com/shiliu-ai/go-atlas/aether/response"
)

func init() {
	// Report API field names (json/form/uri tags) instead of Go struct field
	// names in validation errors so responses match the wire contract.
	if v, ok := binding.Validator.Engine().(*validator.Validate); ok {
		v.RegisterTagNameFunc(extractTagName)
	}
}

func extractTagName(fld reflect.StructField) string {
	for _, tagKey := range []string{"json", "form", "uri"} {
		tag := fld.Tag.Get(tagKey)
		if tag == "" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" {
			return ""
		}
		if name != "" {
			return name
		}
	}
	return fld.Name
}

// Bind binds and validates the request payload into dst.
// On validation failure it writes an error response with field-level details and returns false.
// Usage:
//
//	var req CreateUserReq
//	if !validate.Bind(c, &req) {
//	    return
//	}
func Bind(c *gin.Context, dst any) bool {
	if err := c.ShouldBind(dst); err != nil {
		handleBindError(c, err)
		return false
	}
	return true
}

// BindJSON is a shorthand for JSON body binding.
func BindJSON(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		handleBindError(c, err)
		return false
	}
	return true
}

// BindQuery is a shorthand for query parameter binding.
func BindQuery(c *gin.Context, dst any) bool {
	if err := c.ShouldBindQuery(dst); err != nil {
		handleBindError(c, err)
		return false
	}
	return true
}

// BindURI is a shorthand for URI parameter binding.
func BindURI(c *gin.Context, dst any) bool {
	if err := c.ShouldBindUri(dst); err != nil {
		handleBindError(c, err)
		return false
	}
	return true
}

func handleBindError(c *gin.Context, err error) {
	ctx := c.Request.Context()

	// Oversized request body enforced by http.MaxBytesReader / atlas.MaxBodyBytes.
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		msg := i18n.T(ctx, i18n.MsgValidateBodyTooLarge)
		response.AbortErr(c, errors.Wrap(errors.Code(http.StatusRequestEntityTooLarge), msg, err))
		return
	}

	msg := formatError(c, err)
	// Wrap the underlying bind error so server-side wide-event logs keep the
	// full diagnostic cause while the client receives the sanitized message.
	response.AbortErr(c, errors.Wrap(errors.CodeBadRequest, msg, err))
}

// formatError converts binding/validation errors into a safe, localized message
// without leaking internal Go struct or type names to clients.
func formatError(c *gin.Context, err error) string {
	ctx := c.Request.Context()

	var ve validator.ValidationErrors
	if errors.As(err, &ve) {
		msgs := make([]string, 0, len(ve))
		for _, fe := range ve {
			msgs = append(msgs, fieldErrorMsg(c, fe))
		}
		return strings.Join(msgs, "; ")
	}

	if errors.Is(err, io.EOF) {
		return i18n.T(ctx, i18n.MsgValidateEmptyBody)
	}

	var syntaxErr *json.SyntaxError
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntaxErr) {
		return i18n.T(ctx, i18n.MsgValidateInvalidJSON)
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return i18n.T(ctx, i18n.MsgValidateInvalidType, typeErr.Field)
		}
		return i18n.T(ctx, i18n.MsgValidateInvalidJSON)
	}

	return i18n.T(ctx, i18n.MsgValidateInvalidPayload)
}

func fieldErrorMsg(c *gin.Context, fe validator.FieldError) string {
	ctx := c.Request.Context()
	field := fe.Field()

	switch fe.Tag() {
	case "required":
		return i18n.T(ctx, i18n.MsgValidateRequired, field)
	case "email":
		return i18n.T(ctx, i18n.MsgValidateEmail, field)
	case "min":
		return i18n.T(ctx, i18n.MsgValidateMin, field, fe.Param())
	case "max":
		return i18n.T(ctx, i18n.MsgValidateMax, field, fe.Param())
	case "len":
		return i18n.T(ctx, i18n.MsgValidateLen, field, fe.Param())
	case "oneof":
		return i18n.T(ctx, i18n.MsgValidateOneOf, field, fe.Param())
	case "gt":
		return i18n.T(ctx, i18n.MsgValidateGT, field, fe.Param())
	case "gte":
		return i18n.T(ctx, i18n.MsgValidateGTE, field, fe.Param())
	case "lt":
		return i18n.T(ctx, i18n.MsgValidateLT, field, fe.Param())
	case "lte":
		return i18n.T(ctx, i18n.MsgValidateLTE, field, fe.Param())
	case "url":
		return i18n.T(ctx, i18n.MsgValidateURL, field)
	default:
		return i18n.T(ctx, i18n.MsgValidateDefault, field, fe.Tag())
	}
}
