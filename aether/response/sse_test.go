package response

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSSEWriter_EventsMultilineJSONCommentAndValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/stream", func(c *gin.Context) {
		sse, err := NewSSE(c)
		if err != nil {
			t.Errorf("NewSSE: %v", err)
			return
		}
		if err := sse.Comment("keep-alive"); err != nil {
			t.Errorf("Comment: %v", err)
			return
		}
		if err := sse.SendWithID("1", "token", map[string]string{"delta": "hi"}); err != nil {
			t.Errorf("SendWithID JSON: %v", err)
			return
		}
		if err := sse.SendData("line1\nline2"); err != nil {
			t.Errorf("SendData multiline: %v", err)
			return
		}
		if err := sse.Send("bad\nevent", "x"); err == nil {
			t.Errorf("expected error for event containing newline")
		}
		if err := sse.SendWithID("bad\rid", "ok", "x"); err == nil {
			t.Errorf("expected error for id containing CR")
		}
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stream", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if xb := w.Header().Get("X-Accel-Buffering"); xb != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", xb)
	}

	want := ": keep-alive\n\n" +
		"id: 1\nevent: token\ndata: {\"delta\":\"hi\"}\n\n" +
		"data: line1\ndata: line2\n\n"
	if got := w.Body.String(); got != want {
		t.Fatalf("body =\n%q\nwant =\n%q", got, want)
	}
}

func TestSSEWriter_StopsOnCancelledContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/stream", nil).WithContext(ctx)

	sse, err := NewSSE(c)
	if err != nil {
		t.Fatalf("NewSSE: %v", err)
	}
	if err := sse.SendData("hello"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
