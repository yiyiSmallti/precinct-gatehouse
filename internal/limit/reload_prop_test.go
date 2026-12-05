package limit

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

	"github.com/yiyiSmallti/precinct-gatehouse/internal/keys"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
	"pgregory.net/rapid"
)

// A database/sql driver that wraps the SQLite driver and lets a test pause
// the limiter at two points, so the interleavings that 5189cf9 closed are
// driven deterministically instead of hoped for:
//
//   - "reload": just after a ledger reload read the key's token sums, before
//     ensureDay assigns them to the in-memory counters;
//   - "charge": just after a charge's ledger write committed, before the
//     release func adds it to the in-memory counters.
//
// While paused, the hook runs one injected operation on another goroutine
// and waits for it, at most hookWait. With the fix the injected operation
// blocks on ledgerMu, so the wait times out and the paused operation goes on
// first; without it the injected operation completes inside the window.

const hookWait = 25 * time.Millisecond

var (
	hookDriverOnce sync.Once
	hookMu         sync.Mutex
	hookPoint      string
	hookFn         func()
)

func armHook(point string, fn func()) {
	hookMu.Lock()
	hookPoint, hookFn = point, fn
	hookMu.Unlock()
}

func fireHook(point string) {
	hookMu.Lock()
	var fn func()
	if hookPoint == point {
		fn = hookFn
		hookPoint, hookFn = "", nil
	}
	hookMu.Unlock()
	if fn != nil {
		fn()
	}
}

type hookDriver struct{ base driver.Driver }

func (d hookDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return hookConn{c}, nil
}

type hookConn struct{ driver.Conn }

func (c hookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil || !strings.Contains(query, "FROM key_token_usage WHERE key_id=?") || !strings.Contains(query, "SUM(CASE") {
		return rows, err
	}
	return hookRows{rows}, nil
}

func (c hookConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil && strings.Contains(query, "INSERT INTO key_token_usage") {
		fireHook("charge")
	}
	return r, err
}

// The limiter sends charges through a prepared statement (store.Stmt), so
// a charge reaches the driver as Stmt.ExecContext, not Conn.ExecContext.
func (c hookConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c hookConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = p.PrepareContext(ctx, query)
	} else {
		st, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return hookStmt{Stmt: st, charge: strings.Contains(query, "INSERT INTO key_token_usage")}, nil
}

type hookStmt struct {
	driver.Stmt
	charge bool
}

func (s hookStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	r, err := s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
	if err == nil && s.charge {
		fireHook("charge")
	}
	return r, err
}

func (s hookStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

type hookRows struct{ driver.Rows }

func (r hookRows) Close() error {
	err := r.Rows.Close()
	fireHook("reload")
	return err
}

// openHookedDB migrates a fresh database with store.Open, then reopens it
// through hookDriver with room for a second connection (WAL lets a writer
// commit while a reload's read is paused).
func openHookedDB(t *testing.T) *sql.DB {
	dir := t.TempDir()
	base, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hookDriverOnce.Do(func() { sql.Register("limit-prop-hook", hookDriver{base.Driver()}) })
	base.Close()
	db, err := sql.Open("limit-prop-hook", "file:"+filepath.Join(dir, "gatehouse.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	return db
}

// inject runs op on another goroutine and waits for it at most hookWait;
// done is closed when op has returned.
func inject(op func()) (hook func(), done chan struct{}) {
	done = make(chan struct{})
	hook = func() {
		go func() { defer close(done); op() }()
		select {
		case <-done:
		case <-time.After(hookWait):
		}
	}
	return hook, done
}

// TestProp_ConcurrentChargesSurviveReloads: a charge and a ledger reload of
// the same key never lose or double a charge, whichever one reaches the
// database first (5189cf9: a reload's stale snapshot could overwrite a charge
// that landed between its query and its assignment, and a reload could count
// a charge that was already in the ledger but not yet in memory). The two
// interleavings are forced through a driver hook at random points of a
// random charge sequence.
func TestProp_ConcurrentChargesSurviveReloads(t *testing.T) {
	db := openHookedDB(t)
	defer db.Close()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		key := fmt.Sprintf("h%d", n)
		lim := New(db)
		// Days only move forward (the limiter never reloads an earlier
		// day), so the reload that races a charge is the rollover to the
		// next day while a charge for the day before is landing.
		var want int64
		steps := rapid.IntRange(1, len(propDays)-1).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			day, next := propDays[i], propDays[i+1]
			tok := int64(rapid.IntRange(1, 1000).Draw(t, "tokens"))
			rel, e := lim.Acquire(key, keys.Limits{}, day)
			if e != nil {
				t.Fatalf("acquire: %+v", e)
			}
			order := rapid.SampledFrom([]string{"charge-in-reload", "reload-in-charge", "plain"}).Draw(t, "order")
			var done chan struct{}
			switch order {
			case "charge-in-reload":
				var hook func()
				hook, done = inject(func() { rel(true, tok) })
				armHook("reload", hook)
				_ = lim.Snapshot(key, next)
			case "reload-in-charge":
				var hook func()
				hook, done = inject(func() { _ = lim.Snapshot(key, next) })
				armHook("charge", hook)
				rel(true, tok)
			default:
				rel(true, tok)
				_ = lim.Snapshot(key, next)
			}
			if done != nil {
				<-done
			}
			armHook("", nil)
			want += tok
			// the key is on next now, so this reads the live counters
			// without a reload that would hide a lost or doubled charge
			s := lim.Snapshot(key, next)
			if s.TokensToday != 0 || s.TokensTotal != want {
				t.Fatalf("step %d (%s, %d tokens): today=%d total=%d, want 0 %d", i, order, tok, s.TokensToday, s.TokensTotal, want)
			}
		}
	})
}
