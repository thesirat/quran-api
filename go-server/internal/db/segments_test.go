package db

import (
	"reflect"
	"testing"
)

func TestUnpackSegmentsRoundTrip(t *testing.T) {
	segs := []AudioSegment{
		{Word: 1, StartMs: 0, EndMs: 720},
		{Word: 2, StartMs: 920, EndMs: 1280},
		{Word: 50, StartMs: 1<<23 - 1, EndMs: 1<<23 - 1},
	}
	blob := make([]byte, 0, 7*len(segs))
	for _, s := range segs {
		blob = append(blob,
			byte(s.Word),
			byte(s.StartMs), byte(s.StartMs>>8), byte(s.StartMs>>16),
			byte(s.EndMs), byte(s.EndMs>>8), byte(s.EndMs>>16),
		)
	}
	got := unpackSegments(blob)
	if !reflect.DeepEqual(got, segs) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", got, segs)
	}
}

func TestUnpackSegmentsBadLen(t *testing.T) {
	// Not a multiple of 7 bytes → return nil rather than crash.
	got := unpackSegments(make([]byte, 13))
	if got != nil {
		t.Fatalf("expected nil for malformed blob, got %v", got)
	}
}
