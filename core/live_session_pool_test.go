package core

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestLiveSessionPool_LRUEvictionAndReuse(t *testing.T) {
	pool := NewLiveSessionPool(2)
	ctx := context.Background()

	var evicted []string
	var mu sync.Mutex
	mkEvict := func(name string) func() bool {
		return func() bool {
			mu.Lock()
			evicted = append(evicted, name)
			mu.Unlock()
			return true
		}
	}

	if err := pool.Acquire(ctx, "a", false, mkEvict("a")); err != nil {
		t.Fatalf("acquire a: %v", err)
	}
	pool.MarkIdle("a")
	time.Sleep(5 * time.Millisecond)

	if err := pool.Acquire(ctx, "b", false, mkEvict("b")); err != nil {
		t.Fatalf("acquire b: %v", err)
	}
	pool.MarkIdle("b")

	// Reuse existing slot without eviction.
	if err := pool.Acquire(ctx, "a", false, mkEvict("a")); err != nil {
		t.Fatalf("re-acquire a: %v", err)
	}
	pool.MarkIdle("a") // now "b" is LRU, "a" is MRU

	if err := pool.Acquire(ctx, "c", false, mkEvict("c")); err != nil {
		t.Fatalf("acquire c: %v", err)
	}
	if pool.Count() != 2 {
		t.Fatalf("count = %d, want 2", pool.Count())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(evicted) != 1 || evicted[0] != "b" {
		t.Fatalf("evicted = %v, want [b]", evicted)
	}
}

func TestLiveSessionPool_PinnedExemptAndNeverDeadlocks(t *testing.T) {
	pool := NewLiveSessionPool(2)
	ctx := context.Background()

	evictPinned := false
	evictIdle := false

	if err := pool.Acquire(ctx, "pinned", true, func() bool { evictPinned = true; return true }); err != nil {
		t.Fatalf("acquire pinned: %v", err)
	}
	pool.MarkIdle("pinned")
	time.Sleep(5 * time.Millisecond)

	if err := pool.Acquire(ctx, "normal", false, func() bool { evictIdle = true; return true }); err != nil {
		t.Fatalf("acquire normal: %v", err)
	}
	pool.MarkIdle("normal")

	// Even though "pinned" is older, "normal" must be evicted instead.
	if err := pool.Acquire(ctx, "third", false, func() bool { return true }); err != nil {
		t.Fatalf("acquire third: %v", err)
	}
	if evictPinned {
		t.Fatal("pinned session must not be evicted")
	}
	if !evictIdle {
		t.Fatal("expected normal idle session to be evicted")
	}

	// Now both "pinned" and "third" are active/exempt; another pinned session
	// must still acquire without blocking.
	if err := pool.Acquire(ctx, "pinned2", true, func() bool { return true }); err != nil {
		t.Fatalf("acquire pinned2: %v", err)
	}
	if pool.Count() != 3 {
		t.Fatalf("count = %d, want 3", pool.Count())
	}
}

func TestLiveSessionPool_FIFOQueueAndCancelBaton(t *testing.T) {
	pool := NewLiveSessionPool(1)
	ctx := context.Background()

	if err := pool.Acquire(ctx, "s1", false, func() bool { return true }); err != nil {
		t.Fatalf("acquire s1: %v", err)
	}

	orderCh := make(chan string, 2)
	startWaiter := func(name string, wctx context.Context) chan error {
		errCh := make(chan error, 1)
		go func() {
			err := pool.Acquire(wctx, name, false, func() bool { return true })
			if err == nil {
				orderCh <- name
			}
			errCh <- err
		}()
		return errCh
	}

	// Queue s2 (will be canceled) and s3 (must still wake up).
	c2, cancel2 := context.WithCancel(ctx)
	err2 := startWaiter("s2", c2)
	time.Sleep(15 * time.Millisecond)
	err3 := startWaiter("s3", ctx)
	time.Sleep(15 * time.Millisecond)

	cancel2()
	if err := <-err2; err == nil {
		t.Fatal("expected s2 to fail with context.Canceled")
	}

	pool.MarkIdle("s1")

	select {
	case got := <-orderCh:
		if got != "s3" {
			t.Fatalf("woke %q, want s3", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for s3 to acquire slot")
	}
	if err := <-err3; err != nil {
		t.Fatalf("s3 err = %v", err)
	}
}

func TestLiveSessionPool_SetLimitWakesWaiters(t *testing.T) {
	pool := NewLiveSessionPool(1)
	ctx := context.Background()

	if err := pool.Acquire(ctx, "s1", false, func() bool { return true }); err != nil {
		t.Fatalf("acquire s1: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- pool.Acquire(ctx, "s2", false, func() bool { return true })
	}()
	time.Sleep(15 * time.Millisecond)

	pool.SetLimit(2)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("s2 err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out after SetLimit(2)")
	}
}
