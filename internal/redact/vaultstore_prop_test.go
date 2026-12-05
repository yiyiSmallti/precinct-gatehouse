package redact

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
	"pgregory.net/rapid"
)

// A wrapped SQLite driver that runs one injected operation right after the
// sweep's first DELETE, between it and the rest of the sweep, waiting for it
// at most 25ms: inside the sweep's write transaction the injected write
// blocks until the commit, outside it lands in the gap.
var (
	vsHookOnce sync.Once
	vsHookMu   sync.Mutex
	vsHookFn   func()
)

type vsHookDriver struct{ base driver.Driver }

func (d vsHookDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return vsHookConn{c}, nil
}

type vsHookConn struct{ driver.Conn }

func (c vsHookConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil && strings.HasPrefix(strings.TrimSpace(query), "DELETE FROM vault_entries WHERE bucket IN") {
		vsHookMu.Lock()
		fn := vsHookFn
		vsHookFn = nil
		vsHookMu.Unlock()
		if fn != nil {
			fn()
		}
	}
	return r, err
}

func (c vsHookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func openVaultHookDB(t *testing.T) *sql.DB {
	dir := t.TempDir()
	base, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	vsHookOnce.Do(func() { sql.Register("vault-prop-hook", vsHookDriver{base.Driver()}) })
	base.Close()
	db, err := sql.Open("vault-prop-hook", "file:"+filepath.Join(dir, "gatehouse.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	return db
}

// TestProp_VaultStoreSweepLeavesNoOrphans: whatever mix of activity
// updates, writes, sweeps, writes that land while a sweep runs, and bucket
// rows lost to earlier races, a sweep leaves no entry without its bucket
// row, and an activity update that recreates a missing bucket row never
// makes that bucket's orphaned entries restorable again (ac5d276; R19 in
// docs/property-tests.md).
func TestProp_VaultStoreSweepLeavesNoOrphans(t *testing.T) {
	db := openVaultHookDB(t)
	defer db.Close()
	vs, err := NewSQLVaultStore(db, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	orphans := func() int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM vault_entries e WHERE NOT EXISTS (SELECT 1 FROM vault_buckets b WHERE b.bucket = e.bucket)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		_, _ = db.Exec(`DELETE FROM vault_entries`)
		_, _ = db.Exec(`DELETE FROM vault_buckets`)
		ids := []string{vs.BucketID(fmt.Sprintf("s%d-a", n)), vs.BucketID(fmt.Sprintf("s%d-b", n))}
		ttl := time.Hour
		now := time.Now()
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			id := rapid.SampledFrom(ids).Draw(t, "bucket")
			switch op := rapid.SampledFrom([]string{"touch", "put", "put", "advance", "sweep", "sweepWithPut", "loseRow"}).Draw(t, "op"); op {
			case "touch":
				var hadRow int
				_ = db.QueryRow(`SELECT COUNT(*) FROM vault_buckets WHERE bucket=?`, id).Scan(&hadRow)
				if _, err := vs.Touch(id, now, ttl); err != nil {
					t.Fatalf("step %d touch: %v", i, err)
				}
				if hadRow == 0 {
					if c, _ := vs.Count(id); c != 0 {
						t.Fatalf("step %d: recreating a lost bucket row made %d orphaned entries restorable", i, c)
					}
				}
			case "put":
				if err := vs.Put(id, fmt.Sprintf("{{P_%d}}", rapid.IntRange(0, 3).Draw(t, "ph")), "v"); err != nil {
					t.Fatalf("step %d put: %v", i, err)
				}
			case "advance":
				now = now.Add(time.Duration(rapid.IntRange(1, 90).Draw(t, "minutes")) * time.Minute)
			case "sweep", "sweepWithPut":
				var wg sync.WaitGroup
				if op == "sweepWithPut" {
					ph := fmt.Sprintf("{{P_%d}}", rapid.IntRange(0, 3).Draw(t, "racingPh"))
					vsHookMu.Lock()
					vsHookFn = func() {
						done := make(chan struct{})
						wg.Add(1)
						go func() { defer wg.Done(); defer close(done); _ = vs.Put(id, ph, "racing") }()
						select {
						case <-done:
						case <-time.After(25 * time.Millisecond):
						}
					}
					vsHookMu.Unlock()
				}
				// either the usual cutoff, or one after the trigger's
				// wall-clock seen_at so that every bucket expires
				cutoff := now.Add(-ttl)
				if rapid.Bool().Draw(t, "expireAll") {
					cutoff = now.Add(time.Hour)
				}
				if err := vs.Sweep(cutoff); err != nil {
					t.Fatalf("step %d sweep: %v", i, err)
				}
				vsHookMu.Lock()
				vsHookFn = nil
				vsHookMu.Unlock()
				if o := orphans(); o != 0 {
					wg.Wait()
					t.Fatalf("step %d (%s): %d entries without a bucket row after the sweep", i, op, o)
				}
				wg.Wait()
			case "loseRow":
				// the state the pre-fix race left behind: entries whose
				// bucket row is gone
				_, _ = db.Exec(`DELETE FROM vault_buckets WHERE bucket=?`, id)
			}
		}
	})
}
