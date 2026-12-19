package metrics

import (
	"sync"
	"testing"
)

func TestNoteHTTP2ErrorCountsByKind(t *testing.T) {
	before := HTTP2Errors()
	NoteHTTP2Error("test-kind-a")
	NoteHTTP2Error("test-kind-a")
	NoteHTTP2Error("test-kind-b")

	after := HTTP2Errors()
	if got := after["test-kind-a"] - before["test-kind-a"]; got != 2 {
		t.Fatalf("kind-a delta = %d, want 2", got)
	}
	if got := after["test-kind-b"] - before["test-kind-b"]; got != 1 {
		t.Fatalf("kind-b delta = %d, want 1", got)
	}
}

func TestNoteHTTP2ErrorConcurrent(t *testing.T) {
	before := HTTP2Errors()["test-concurrent"]
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				NoteHTTP2Error("test-concurrent")
			}
		}()
	}
	wg.Wait()

	if got := HTTP2Errors()["test-concurrent"] - before; got != 16*500 {
		t.Fatalf("concurrent count = %d, want %d", got, 16*500)
	}
}
