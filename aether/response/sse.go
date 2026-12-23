package response

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// SSEWriter streams Server-Sent Events (WHATWG EventSource) over a Gin
// response. It clears the per-connection WriteDeadline so long-lived streams
// (e.g. AI token streaming, live notifications) are not severed by
// server.write_timeout, disables reverse-proxy buffering (X-Accel-Buffering:
// no), and flushes after every event.
type SSEWriter struct {
	c  *gin.Context
	rc *http.ResponseController
}

// NewSSE prepares c for Server-Sent Events streaming and flushes the response
// headers immediately.
func NewSSE(c *gin.Context) (*SSEWriter, error) {
	if c == nil || c.Writer == nil {
		return nil, fmt.Errorf("response: nil gin context")
	}
	rc := http.NewResponseController(c.Writer)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !stderrors.Is(err, stderrors.ErrUnsupported) {
		return nil, fmt.Errorf("response: clear write deadline: %w", err)
	}

	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	if err := rc.Flush(); err != nil && !stderrors.Is(err, stderrors.ErrUnsupported) {
		return nil, fmt.Errorf("response: flush sse headers: %w", err)
	}
	return &SSEWriter{c: c, rc: rc}, nil
}

// Context returns the request context, which is cancelled when the client
// disconnects.
func (s *SSEWriter) Context() context.Context {
	if s == nil || s.c == nil || s.c.Request == nil {
		return context.Background()
	}
	return s.c.Request.Context()
}

// Send writes an SSE event and flushes it immediately.
// If event is non-empty, an "event: <event>" line is emitted.
// Strings and []byte are written verbatim (splitting multi-line payloads across
// multiple "data:" lines per the SSE spec); all other non-nil values are
// JSON-marshaled.
func (s *SSEWriter) Send(event string, data any) error {
	return s.SendWithID("", event, data)
}

// SendData is shorthand for Send("", data).
func (s *SSEWriter) SendData(data any) error {
	return s.SendWithID("", "", data)
}

// SendWithID writes an SSE event with an optional id and event name, then
// flushes immediately.
func (s *SSEWriter) SendWithID(id, event string, data any) error {
	if err := s.Context().Err(); err != nil {
		return err
	}
	if strings.ContainsAny(id, "\r\n") {
		return fmt.Errorf("response: sse id must not contain CR or LF")
	}
	if strings.ContainsAny(event, "\r\n") {
		return fmt.Errorf("response: sse event must not contain CR or LF")
	}

	var payload string
	switch v := data.(type) {
	case nil:
		payload = ""
	case string:
		payload = v
	case []byte:
		payload = string(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("response: marshal sse data: %w", err)
		}
		payload = string(b)
	}

	var buf bytes.Buffer
	if id != "" {
		buf.WriteString("id: ")
		buf.WriteString(id)
		buf.WriteByte('\n')
	}
	if event != "" {
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteByte('\n')
	}
	// Normalize CRLF/CR to LF and prefix every line with "data: ".
	payload = strings.ReplaceAll(payload, "\r\n", "\n")
	payload = strings.ReplaceAll(payload, "\r", "\n")
	for _, line := range strings.Split(payload, "\n") {
		buf.WriteString("data: ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')

	if _, err := s.c.Writer.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := s.rc.Flush(); err != nil && !stderrors.Is(err, stderrors.ErrUnsupported) {
		return err
	}
	return nil
}

// Comment writes an SSE comment line (": <text>") and flushes immediately.
// Useful for periodic keep-alive heartbeats through proxies and load balancers.
func (s *SSEWriter) Comment(text string) error {
	if err := s.Context().Err(); err != nil {
		return err
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	var buf bytes.Buffer
	for _, line := range strings.Split(text, "\n") {
		buf.WriteString(": ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')

	if _, err := s.c.Writer.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := s.rc.Flush(); err != nil && !stderrors.Is(err, stderrors.ErrUnsupported) {
		return err
	}
	return nil
}
