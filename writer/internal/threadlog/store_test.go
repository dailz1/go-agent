//go:build linux

package threadlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/dailz1/go-agent/store"
)

func testRecord(id, input string) store.Record {
	raw, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		panic(err)
	}
	return store.Record{ID: id, Kind: store.KindInputQueued, Schema: store.SchemaV2, Payload: raw}
}

func TestStoreCapPreservesAppendIdempotency(t *testing.T) {
	t.Parallel()
	log := New(t.TempDir())
	existing := testRecord("q-1", "existing input")
	log.limit = appendBound([]store.Record{existing})
	ctx := t.Context()
	if head, err := log.Append(ctx, "test", 0, existing); err != nil || head != 1 {
		t.Fatalf("initial append = %d, %v", head, err)
	}
	if head, err := log.Append(ctx, "test", 0, existing); err != nil || head != 1 {
		t.Fatalf("same record at cap = %d, %v", head, err)
	}
	if _, err := log.Append(ctx, "test", 1, testRecord("q-2", "new input")); !errors.Is(err, ErrLogLimit) {
		t.Fatalf("new record at cap = %v", err)
	}
	history, err := log.History(ctx, "test", 0)
	if err != nil || len(history) != 1 || history[0].ID != existing.ID {
		t.Fatalf("cap changed history: %+v, %v", history, err)
	}
	if err := log.Delete(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if state, err := log.Latest(ctx, "test"); err != nil || state.Head != 0 {
		t.Fatalf("reopen after delete: %+v, %v", state, err)
	}
}

func BenchmarkStoreLatestReopen(b *testing.B) {
	for _, count := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d_records", count), func(b *testing.B) {
			log := New(b.TempDir())
			records := make([]store.Record, count)
			for i := range records {
				records[i] = testRecord(fmt.Sprintf("q-%d", i), "a modest steering message")
			}
			if _, err := log.Append(b.Context(), "bench", 0, records...); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := log.Latest(b.Context(), "bench"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
