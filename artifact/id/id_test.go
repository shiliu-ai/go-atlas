package id

import (
	"strings"
	"sync"
	"testing"
)

func TestUUID_FormatAndVersion(t *testing.T) {
	u := UUID()
	if len(u) != 36 {
		t.Fatalf("UUID len = %d, want 36 (%q)", len(u), u)
	}
	if u[14] != '4' {
		t.Fatalf("UUID version char = %q, want '4' (%q)", u[14], u)
	}
	if !strings.ContainsRune("89ab", rune(u[19])) {
		t.Fatalf("UUID variant char = %q, want one of 8/9/a/b (%q)", u[19], u)
	}
}

func TestUUIDv7_FormatMonotonicityAndUniqueness(t *testing.T) {
	const n = 5000
	prev := ""
	seen := make(map[string]struct{}, n)
	for i := range n {
		u := UUIDv7()
		if len(u) != 36 {
			t.Fatalf("UUIDv7 len = %d, want 36 (%q)", len(u), u)
		}
		if u[14] != '7' {
			t.Fatalf("UUIDv7 version char = %q, want '7' (%q)", u[14], u)
		}
		if !strings.ContainsRune("89ab", rune(u[19])) {
			t.Fatalf("UUIDv7 variant char = %q, want one of 8/9/a/b (%q)", u[19], u)
		}
		if prev != "" && u <= prev {
			t.Fatalf("UUIDv7 not strictly monotonic at %d: %q <= %q", i, u, prev)
		}
		if _, dup := seen[u]; dup {
			t.Fatalf("duplicate UUIDv7 generated: %q", u)
		}
		seen[u] = struct{}{}
		prev = u
	}
}

func TestUUIDv7_ConcurrentUniqueness(t *testing.T) {
	const workers = 8
	const perWorker = 500
	ch := make(chan string, workers*perWorker)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				ch <- UUIDv7()
			}
		}()
	}
	wg.Wait()
	close(ch)

	seen := make(map[string]struct{}, workers*perWorker)
	for u := range ch {
		if _, dup := seen[u]; dup {
			t.Fatalf("concurrent duplicate UUIDv7: %q", u)
		}
		seen[u] = struct{}{}
	}
}

func TestNanoIDAndSnowflake(t *testing.T) {
	if got := NanoID(); len(got) != 21 {
		t.Fatalf("NanoID default len = %d, want 21", len(got))
	}
	if got := NanoID(12); len(got) != 12 {
		t.Fatalf("NanoID(12) len = %d, want 12", len(got))
	}

	sf, err := NewSnowflake(42)
	if err != nil {
		t.Fatalf("NewSnowflake: %v", err)
	}
	a := sf.MustGenerate()
	b := sf.MustGenerate()
	if b <= a {
		t.Fatalf("Snowflake IDs not monotonic: %d <= %d", b, a)
	}
	if _, err := NewSnowflake(MaxWorkerID + 1); err == nil {
		t.Fatal("expected error for out-of-range workerID")
	}
}
