package cache

import (
	"errors"
	"sync/atomic"
	"testing"
)

type counter struct{ n atomic.Int64 }

func (c *counter) Inc() { c.n.Add(1) }

type gauge struct{ v atomic.Int64 }

func (g *gauge) Set(v float64) { g.v.Store(int64(v)) }

func TestMemoGetMiss(t *testing.T) {
	hits, misses := &counter{}, &counter{}
	entries := &gauge{}
	c := NewMemo[int, string](4, hits, misses, entries)
	if _, ok := c.Get(7); ok {
		t.Fatal("Get on empty must miss")
	}
	if hits.n.Load() != 0 || misses.n.Load() != 1 {
		t.Errorf("counters: hits=%d misses=%d", hits.n.Load(), misses.n.Load())
	}
}

func TestMemoGetOrFetch(t *testing.T) {
	hits, misses := &counter{}, &counter{}
	entries := &gauge{}
	c := NewMemo[int, string](4, hits, misses, entries)

	var calls atomic.Int64
	fetch := func() (string, error) {
		calls.Add(1)
		return "v", nil
	}

	for i := 0; i < 5; i++ {
		v, err := c.GetOrFetch(1, fetch)
		if err != nil || v != "v" {
			t.Fatalf("GetOrFetch: v=%q err=%v", v, err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("fetch invoked %d times, want 1", calls.Load())
	}
	if hits.n.Load() != 4 || misses.n.Load() != 1 {
		t.Errorf("counters: hits=%d misses=%d (want 4/1)", hits.n.Load(), misses.n.Load())
	}
	if entries.v.Load() != 1 {
		t.Errorf("entries gauge=%d, want 1", entries.v.Load())
	}
}

func TestMemoGetOrFetchErrorNotCached(t *testing.T) {
	c := NewMemo[int, string](4, &counter{}, &counter{}, &gauge{})
	wantErr := errors.New("boom")

	var calls atomic.Int64
	fetch := func() (string, error) {
		calls.Add(1)
		return "", wantErr
	}

	for i := 0; i < 3; i++ {
		if _, err := c.GetOrFetch(1, fetch); !errors.Is(err, wantErr) {
			t.Fatalf("err=%v want %v", err, wantErr)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("fetch invoked %d times, want 3 (errors must not cache)", calls.Load())
	}
}

func TestLRUEvictsByCount(t *testing.T) {
	hits, misses := &counter{}, &counter{}
	entries := &gauge{}
	c, err := NewLRU[int, int](3, hits, misses, entries)
	if err != nil {
		t.Fatal(err)
	}
	c.Add(1, 1)
	c.Add(2, 2)
	c.Add(3, 3)
	c.Add(4, 4) // evicts 1 (oldest)
	if _, ok := c.Get(1); ok {
		t.Error("key 1 should have been evicted")
	}
	for _, k := range []int{2, 3, 4} {
		if _, ok := c.Get(k); !ok {
			t.Errorf("key %d should be present", k)
		}
	}
	if c.Len() != 3 {
		t.Errorf("Len=%d, want 3", c.Len())
	}
}
