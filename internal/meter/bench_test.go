package meter

import (
	"database/sql"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// BenchmarkRequestWrites measures the two metering writes every gateway
// request makes (one usage row, one request_log row), through the fully
// synchronous handle and through the relaxed telemetry handle the server
// uses.
func BenchmarkRequestWrites(b *testing.B) {
	for _, relaxed := range []bool{false, true} {
		name := "sync=full"
		if relaxed {
			name = "sync=normal"
		}
		b.Run(name, func(b *testing.B) {
			dir := b.TempDir()
			db, err := store.Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			m := New(db)
			if relaxed {
				w, err := store.OpenRelaxed(dir)
				if err != nil {
					b.Fatal(err)
				}
				defer w.Close()
				m.SetWriteDB(w)
			}
			benchWrites(b, m, db)
		})
	}
}

func benchWrites(b *testing.B, m *Meter, _ *sql.DB) {
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := m.Add(Record{RequestID: "req_0123456789abcdef", Time: now, TokenID: "tok_local", TokenName: "local",
			RequestedModel: "auto", Model: "p/m1", Target: "external", PromptTokens: 1200, CompletionTokens: 300, Cost: 0.0012, Status: 200, Latency: 1500 * time.Millisecond}); err != nil {
			b.Fatal(err)
		}
		if err := m.LogRequest(RequestLogEntry{RequestID: "req_0123456789abcdef", Time: now, KeyID: "tok_local", KeyName: "local", Protocol: "chat",
			ClientIP: "127.0.0.1", RequestedModel: "auto", Model: "p/m1", Status: 200, PromptTokens: 1200, CompletionTokens: 300,
			LatencyMS: 1500, TTFTMS: 300, Admitted: true, RedactionMode: "mask", RedactionCount: 2}); err != nil {
			b.Fatal(err)
		}
	}
}
