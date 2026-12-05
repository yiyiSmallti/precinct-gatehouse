package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for the audit forwarder; ids refer to docs/property-tests.md.

type nopSink struct{}

func (nopSink) Write(Record) error { return nil }

// propWriter is an AuditSink plugin that, while each batch is in flight,
// lets the gateway write more records (which may overflow the queue), then
// accepts or fails the batch.
type propWriter struct {
	during    func() (writes int, fail bool)
	f         *Forwarder
	next      *int
	delivered []int
}

func (w *propWriter) Write(_ context.Context, records [][]byte) (int, error) {
	k, fail := w.during()
	for i := 0; i < k; i++ {
		_ = w.f.Write(Record{RequestID: strconv.Itoa(*w.next)})
		*w.next++
	}
	if fail {
		return 0, errors.New("sink down")
	}
	for _, b := range records {
		w.delivered = append(w.delivered, propRecordID(b))
	}
	return len(records), nil
}

func propRecordID(b []byte) int {
	const key = `"request_id":"`
	i := bytes.Index(b, []byte(key)) + len(key)
	id, _ := strconv.Atoi(string(b[i : i+bytes.IndexByte(b[i:], '"')]))
	return id
}

// TestProp_AuditForwarderNeverLosesQueuedRecords: whatever the queue fill
// and however many records arrive (and overflow the queue) while a batch is
// in flight, every record reaches the sink at most once and in order, the
// newest QueueLimit records always reach it, and the only records missing
// are ones the overflow dropped (8d0e94c: after an overflow during a write,
// the forwarder removed unsent records along with the sent batch).
func TestProp_AuditForwarderNeverLosesQueuedRecords(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// queued records as Forwarder.Write encodes them, built once
	encoded := make([][]byte, QueueLimit)
	for i := range encoded {
		encoded[i], _ = json.Marshal(Record{RequestID: strconv.Itoa(i)})
	}
	rapid.Check(t, func(t *rapid.T) {
		f := NewForwarder(nopSink{}, log)
		next := 0
		w := &propWriter{f: f, next: &next}
		s := &fwdSink{name: "p", w: w, wake: make(chan struct{}, 1)}
		f.sinks = []*fwdSink{s}
		pre := rapid.SampledFrom([]int{0, 1, BatchSize - 1, BatchSize + 1, QueueLimit - BatchSize, QueueLimit - 1, QueueLimit}).Draw(t, "prefill")
		pre += rapid.IntRange(-3, 3).Draw(t, "prefillJitter")
		next = max(0, min(pre, QueueLimit))
		s.queue = append([][]byte(nil), encoded[:next]...)
		rounds := rapid.IntRange(1, 6).Draw(t, "rounds")
		w.during = func() (int, bool) {
			if rounds == 0 {
				return 0, false // final drain: nothing new arrives
			}
			rounds--
			return rapid.SampledFrom([]int{0, 1, 7, BatchSize - 1, BatchSize, BatchSize + 3, 2*BatchSize + 1}).Draw(t, "inFlightWrites"), rapid.IntRange(0, 3).Draw(t, "fail") == 0
		}
		for i := 0; i < 50 && (rounds > 0 || len(s.queue) > 0); i++ {
			s.flushOnce(log)
		}
		if len(s.queue) != 0 {
			t.Fatalf("queue not drained: %d left", len(s.queue))
		}
		seen := map[int]bool{}
		for i, id := range w.delivered {
			if seen[id] || (i > 0 && id < w.delivered[i-1]) {
				t.Fatalf("record %d delivered twice or out of order (delivered %v...)", id, w.delivered[:i+1])
			}
			seen[id] = true
		}
		missing := 0
		for id := 0; id < next; id++ {
			if !seen[id] {
				missing++
				if id >= next-QueueLimit {
					t.Fatalf("record %d of %d (within the newest %d) never delivered", id, next, QueueLimit)
				}
			}
		}
		if uint64(missing) > s.shifted {
			t.Fatalf("%d records missing, only %d dropped by overflow", missing, s.shifted)
		}
	})
}
