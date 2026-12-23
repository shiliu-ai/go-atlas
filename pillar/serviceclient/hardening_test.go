package serviceclient

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/shiliu-ai/go-atlas/aether/log"
)

func TestBuildURL_PreservesExistingQueryString(t *testing.T) {
	c := &Client{baseURL: "http://svc.example.com"}
	got := c.buildURL("/v1/users?active=1", url.Values{"page": {"2"}})
	want := "http://svc.example.com/v1/users?active=1&page=2"
	if got != want {
		t.Fatalf("buildURL = %q, want %q", got, want)
	}
}

func TestForwardHeaders_FallsBackToContextRequestID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := log.WithRequestID(c.Request.Context(), "edge-req-123")
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.Use(ForwardHeaders())
	var forwarded string
	r.GET("/test", func(c *gin.Context) {
		outReq := httptest.NewRequest(http.MethodGet, "http://downstream/api", nil)
		forwardHeaders(c.Request.Context(), outReq, true)
		forwarded = outReq.Header.Get("X-Request-ID")
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/test", nil))
	if forwarded != "edge-req-123" {
		t.Fatalf("forwarded X-Request-ID = %q, want edge-req-123", forwarded)
	}
}
