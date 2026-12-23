package validate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/text/language"

	"github.com/shiliu-ai/go-atlas/aether/i18n"
	"github.com/shiliu-ai/go-atlas/aether/response"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type sampleReq struct {
	Email string `json:"email" binding:"required,email"`
	Age   int    `json:"age" binding:"gte=18"`
}

func newValidateEngine() *gin.Engine {
	bundle := i18n.NewBundle(language.English)
	i18n.RegisterDefaults(bundle)

	e := gin.New()
	e.Use(i18n.Middleware(bundle))
	e.POST("/users", func(c *gin.Context) {
		var req sampleReq
		if !BindJSON(c, &req) {
			return
		}
		response.OK(c, req)
	})
	return e
}

func TestBindJSON_UsesJSONTagNamesAndLocalizes(t *testing.T) {
	e := newValidateEngine()

	// English: must report "email" (JSON tag), not "Email" (Go field name).
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/users", strings.NewReader(`{"email":"bad","age":10}`))
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	var r response.R
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.Contains(r.Message, "email") || strings.Contains(r.Message, "Email") {
		t.Fatalf("message should use json tag name 'email', got %q", r.Message)
	}

	// Structured field-level details must be attached in r.Data.
	var typed struct {
		Code    int          `json:"code"`
		Message string       `json:"message"`
		Data    []FieldError `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &typed); err != nil {
		t.Fatalf("unmarshal typed: %v", err)
	}
	if len(typed.Data) != 2 {
		t.Fatalf("field errors len = %d, want 2: %+v", len(typed.Data), typed.Data)
	}
	if typed.Data[0].Field != "email" || typed.Data[0].Tag != "email" {
		t.Fatalf("first field error = %+v, want field=email tag=email", typed.Data[0])
	}
	if typed.Data[1].Field != "age" || typed.Data[1].Tag != "gte" {
		t.Fatalf("second field error = %+v, want field=age tag=gte", typed.Data[1])
	}

	// Chinese locale via Accept-Language.
	wZH := httptest.NewRecorder()
	reqZH := httptest.NewRequest(http.MethodPost, "/users", strings.NewReader(`{}`))
	reqZH.Header.Set("Content-Type", "application/json")
	reqZH.Header.Set("Accept-Language", "zh-CN")
	e.ServeHTTP(wZH, reqZH)
	var rZH response.R
	_ = json.Unmarshal(wZH.Body.Bytes(), &rZH)
	if !strings.Contains(rZH.Message, "不能为空") {
		t.Fatalf("expected localized Chinese message, got %q", rZH.Message)
	}
}

func TestBindJSON_SanitizesTypeSyntaxAndEmptyBodyErrors(t *testing.T) {
	e := newValidateEngine()

	cases := []struct {
		name      string
		body      string
		wantSub   string
		forbidSub string
	}{
		{"empty body", "", "request body is empty", "EOF"},
		{"syntax error", `{"email":`, "invalid JSON format", "unexpected"},
		{"type mismatch hides Go struct/type", `{"email":"a@b.com","age":"not-an-int"}`, "age has an invalid type", "sampleReq"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/users", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			e.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", w.Code)
			}
			var r response.R
			if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !strings.Contains(r.Message, tc.wantSub) {
				t.Fatalf("message = %q, want substring %q", r.Message, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(r.Message, tc.forbidSub) {
				t.Fatalf("message leaked internal detail %q: %q", tc.forbidSub, r.Message)
			}
			if tc.name == "type mismatch hides Go struct/type" {
				var typed struct {
					Data []FieldError `json:"data"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &typed); err != nil {
					t.Fatalf("unmarshal typed: %v", err)
				}
				if len(typed.Data) != 1 || typed.Data[0].Field != "age" || typed.Data[0].Tag != "type" {
					t.Fatalf("type error details = %+v, want single age/type FieldError", typed.Data)
				}
			}
		})
	}
}

func TestBindJSON_Returns413OnMaxBytesError(t *testing.T) {
	bundle := i18n.NewBundle(language.English)
	i18n.RegisterDefaults(bundle)

	e := gin.New()
	e.Use(i18n.Middleware(bundle))
	e.POST("/limited", func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16)
		var req sampleReq
		if !BindJSON(c, &req) {
			return
		}
		response.OK(c, req)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/limited", strings.NewReader(`{"email":"user@example.com","age":25}`))
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body: %s)", w.Code, w.Body.String())
	}
}

func TestExtractTagName_JSONDashFallsThroughToURI(t *testing.T) {
	type uriReq struct {
		ID string `json:"-" uri:"user_id"`
	}
	fld, _ := reflect.TypeOf(uriReq{}).FieldByName("ID")
	if got := extractTagName(fld); got != "user_id" {
		t.Fatalf("extractTagName = %q, want user_id", got)
	}
}
