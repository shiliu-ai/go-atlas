package pagination

import (
	"math"
	"testing"
)

func TestOffset_GuardsNegativeAndOverflow(t *testing.T) {
	neg := Request{Page: -5, Size: 20}
	if got := neg.Offset(); got != 0 {
		t.Fatalf("negative page Offset = %d, want 0", got)
	}

	huge := Request{Page: math.MaxInt, Size: 100}
	if got := huge.Offset(); got != math.MaxInt {
		t.Fatalf("overflow Offset = %d, want MaxInt", got)
	}

	r := Request{Page: math.MaxInt, Size: 20}
	r.Normalize()
	if r.Page != MaxPage {
		t.Fatalf("normalized Page = %d, want %d", r.Page, MaxPage)
	}
}
