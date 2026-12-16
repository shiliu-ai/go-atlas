package pagination

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestNormalizeAndOffset(t *testing.T) {
	cases := []struct {
		name       string
		in         Request
		wantPage   int
		wantSize   int
		wantOffset int
	}{
		{"defaults on zero", Request{}, DefaultPage, DefaultSize, 0},
		{"negative clamped", Request{Page: -2, Size: -5}, DefaultPage, DefaultSize, 0},
		{"size capped at MaxSize", Request{Page: 3, Size: 999}, 3, MaxSize, 200},
		{"normal page", Request{Page: 2, Size: 15}, 2, 15, 15},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.in
			r.Normalize()
			if r.Page != tc.wantPage || r.Size != tc.wantSize || r.Offset() != tc.wantOffset {
				t.Fatalf("got page=%d size=%d offset=%d, want %d/%d/%d",
					r.Page, r.Size, r.Offset(), tc.wantPage, tc.wantSize, tc.wantOffset)
			}
		})
	}
}

func TestFromContextAndNewResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Nil context gracefully returns normalized defaults.
	nilPG := FromContext(nil)
	if nilPG.Page != DefaultPage || nilPG.Size != DefaultSize {
		t.Fatalf("FromContext(nil) = %+v, want defaults", nilPG)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/items?page=4&size=25", nil)

	pg := FromContext(c)
	if pg.Page != 4 || pg.Size != 25 || pg.Offset() != 75 {
		t.Fatalf("FromContext = %+v, want page=4 size=25 offset=75", pg)
	}

	resp := NewResponse([]string{"a", "b"}, 100, pg)
	if resp.Total != 100 || resp.Page != 4 || resp.Size != 25 || len(resp.List) != 2 {
		t.Fatalf("NewResponse = %+v", resp)
	}

	// Nil slice must serialize as [] instead of null.
	var nilItems []string
	emptyResp := NewResponse(nilItems, 0, pg)
	b, err := json.Marshal(emptyResp)
	if err != nil {
		t.Fatalf("marshal emptyResp: %v", err)
	}
	if !strings.Contains(string(b), `"list":[]`) {
		t.Fatalf("expected JSON empty array for nil list, got %s", b)
	}
}
