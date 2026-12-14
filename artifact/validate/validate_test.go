package validate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
