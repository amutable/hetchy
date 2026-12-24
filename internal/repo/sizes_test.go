package repo

import "testing"

// Memory figures are shares of the budget, unless configured, and the
// fixed defaults without a budget.
func TestSizes(t *testing.T) {
	if got := (&Repos{}).Sizes(); got.Cache != DefaultCacheMaxBytes || got.Chunk != DefaultChunkSize ||
		got.MaxObject != DefaultMaxObjectBytes || got.Spill != DefaultSpillBytes {
		t.Fatalf("no budget: %+v", got)
	}
	r := &Repos{MemoryBytes: 512 << 20, MaxObjectBytes: 100 << 20}
	want := Sizes{Cache: 128 << 20, Chunk: 32 << 20, MaxObject: 100 << 20, Spill: 32 << 20, Bases: 64 << 20, Decoded: 32 << 20}
	if got := r.Sizes(); got != want {
		t.Fatalf("512 MiB, objects set to 100 MiB: %+v, want %+v", got, want)
	}
}
