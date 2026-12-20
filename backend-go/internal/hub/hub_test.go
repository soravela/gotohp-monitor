package hub

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// The published snapshot is immutable: Update() must publish a copy so that
// concurrent readers never observe a torn generation counter. Before the fix
// the code did `snap := h.Load(); snap.Gen++`, which mutated the shared value
// in place while other goroutines read it.
func TestUpdatePublishesCopy(t *testing.T) {
	h := New()
	before := h.Load()

	h.Update(func(s *CatalogSnapshot) { s.LocalCount = 42 })

	after := h.Load()
	if after == before {
		t.Fatal("Update must publish a new snapshot, not mutate the old one")
	}
	if before.LocalCount != 0 {
		t.Fatalf("the previous snapshot was mutated: LocalCount=%d", before.LocalCount)
	}
	if after.LocalCount != 42 {
		t.Fatalf("LocalCount=%d, want 42", after.LocalCount)
	}
	if after.Gen != before.Gen+1 {
		t.Fatalf("Gen=%d, want %d", after.Gen, before.Gen+1)
	}
}

// Concurrent readers and writers must not race (run with -race).
func TestUpdateIsRaceFree(t *testing.T) {
	h := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				h.Update(func(s *CatalogSnapshot) { s.LocalCount = n })
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 400; j++ {
				snap := h.Load()
				_ = snap.Gen
				_ = snap.LocalCount
			}
		}()
	}
	wg.Wait()
}

func TestBroadcastSSEWireFormat(t *testing.T) {
	h := New()
	if h.ClientCount() != 0 {
		t.Fatalf("ClientCount = %d, want 0", h.ClientCount())
	}
	ch, unsub := h.Subscribe()
	if h.ClientCount() != 1 {
		t.Fatalf("ClientCount = %d, want 1", h.ClientCount())
	}
	h.Broadcast("live", map[string]any{"done": 7})
	select {
	case frame := <-ch:
		s := string(frame)
		if !strings.HasPrefix(s, "event: live\ndata: ") || !strings.HasSuffix(s, "\n\n") || !strings.Contains(s, `"done":7`) {
			t.Fatalf("unexpected SSE wire frame: %q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE frame")
	}
	unsub()
	if h.ClientCount() != 0 {
		t.Fatalf("after unsub ClientCount = %d, want 0", h.ClientCount())
	}
}
