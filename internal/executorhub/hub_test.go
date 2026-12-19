package executorhub

import (
	"sync"
	"testing"
	"time"
)

func received(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(50 * time.Millisecond):
		return false
	}
}

func TestNotifyWakesOnlyTargetExecutor(t *testing.T) {
	h := New()
	a, cancelA := h.Subscribe(1)
	defer cancelA()
	b, cancelB := h.Subscribe(2)
	defer cancelB()

	h.Notify(1)

	if !received(a) {
		t.Fatal("executor 1 was not notified")
	}
	if received(b) {
		t.Fatal("executor 2 was notified by Notify(1)")
	}
}

func TestNotifyCoalescesPendingWakeups(t *testing.T) {
	h := New()
	ch, cancel := h.Subscribe(1)
	defer cancel()

	for i := 0; i < 10; i++ {
		h.Notify(1)
	}

	if !received(ch) {
		t.Fatal("expected one pending wakeup")
	}
	if received(ch) {
		t.Fatal("repeated Notify should coalesce into a single wakeup")
	}
}

func TestNotifyAllWakesEveryExecutor(t *testing.T) {
	h := New()
	var chans []<-chan struct{}
	for id := int64(1); id <= 3; id++ {
		ch, cancel := h.Subscribe(id)
		defer cancel()
		chans = append(chans, ch)
	}

	h.NotifyAll()

	for i, ch := range chans {
		if !received(ch) {
			t.Fatalf("executor %d was not notified by NotifyAll", i+1)
		}
	}
}

func TestCancelStopsNotifications(t *testing.T) {
	h := New()
	ch, cancel := h.Subscribe(1)
	cancel()

	h.Notify(1)
	h.NotifyAll()

	if received(ch) {
		t.Fatal("cancelled subscriber still received a notification")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[1]; ok {
		t.Fatal("empty executor set was not removed after cancel")
	}
}

func TestCancelKeepsOtherSubscribers(t *testing.T) {
	h := New()
	first, cancelFirst := h.Subscribe(1)
	second, cancelSecond := h.Subscribe(1)
	defer cancelSecond()

	cancelFirst()
	h.Notify(1)

	if received(first) {
		t.Fatal("cancelled subscriber was notified")
	}
	if !received(second) {
		t.Fatal("remaining subscriber lost its notification")
	}
}

func TestConcurrentSubscribeNotifyCancel(t *testing.T) {
	h := New()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				ch, cancel := h.Subscribe(id % 3)
				h.Notify(id % 3)
				select {
				case <-ch:
				default:
				}
				cancel()
			}
		}(int64(g))
	}
	wg.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) != 0 {
		t.Fatalf("leaked subscriber sets: %d", len(h.subs))
	}
}
