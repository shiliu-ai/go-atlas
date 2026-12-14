package jsonutil

import (
	"bytes"
	"strings"
	"testing"
)

type samplePayload struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func TestMarshalUnmarshalAndStrings(t *testing.T) {
	in := samplePayload{Name: "atlas", Count: 42}

	data, err := Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !IsValid(data) {
		t.Fatalf("IsValid(%q) = false, want true", data)
	}

	var out samplePayload
	if err := Unmarshal(data, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round-trip = %+v, want %+v", out, in)
	}

	s, err := ToString(in)
	if err != nil {
		t.Fatalf("ToString: %v", err)
	}
	if !IsValidString(s) || IsValidString("{bad") {
		t.Fatalf("IsValidString check failed for %q", s)
	}

	var fromStr samplePayload
	if err := FromString(s, &fromStr); err != nil {
		t.Fatalf("FromString: %v", err)
	}
	if fromStr != in {
		t.Fatalf("FromString = %+v, want %+v", fromStr, in)
	}

	if got := MustToString(in); got != s {
		t.Fatalf("MustToString = %q, want %q", got, s)
	}
	var mustOut samplePayload
	MustUnmarshal(MustMarshal(in), &mustOut)
	if mustOut != in {
		t.Fatalf("MustUnmarshal = %+v, want %+v", mustOut, in)
	}
}

func TestMustHelpersPanicOnInvalidInput(t *testing.T) {
	t.Run("MustMarshal panics on unmarshalable type", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from MustMarshal(chan int)")
			}
		}()
		_ = MustMarshal(make(chan int))
	})

	t.Run("MustUnmarshal panics on invalid JSON", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from MustUnmarshal")
			}
		}()
		var out samplePayload
		MustUnmarshal([]byte("{invalid"), &out)
	})
}

func TestPrettyAndStreamEncodeDecode(t *testing.T) {
	in := samplePayload{Name: "atlas", Count: 3}

	pretty, err := Pretty(in)
	if err != nil {
		t.Fatalf("Pretty: %v", err)
	}
	if !strings.Contains(string(pretty), "\n  \"name\"") {
		t.Fatalf("expected indented JSON, got:\n%s", pretty)
	}

	prettyStr, err := PrettyString(in)
	if err != nil || prettyStr != string(pretty) {
		t.Fatalf("PrettyString = (%q, %v), want %q", prettyStr, err, pretty)
	}

	var buf bytes.Buffer
	if err := Encode(&buf, in); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var decoded samplePayload
	if err := Decode(&buf, &decoded); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if decoded != in {
		t.Fatalf("Decode = %+v, want %+v", decoded, in)
	}
}

func TestToMapAndFromMap(t *testing.T) {
	in := samplePayload{Name: "atlas", Count: 7}
	m, err := ToMap(in)
	if err != nil {
		t.Fatalf("ToMap: %v", err)
	}
	if m["name"] != "atlas" || m["count"] != float64(7) {
		t.Fatalf("unexpected map: %+v", m)
	}

	var out samplePayload
	if err := FromMap(m, &out); err != nil {
		t.Fatalf("FromMap: %v", err)
	}
	if out != in {
		t.Fatalf("FromMap = %+v, want %+v", out, in)
	}
}
