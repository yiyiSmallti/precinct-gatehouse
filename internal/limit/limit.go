// Package limit enforces per-key limits in memory: request counts
// (concurrency, RPM, daily RPD) and token quotas (daily, monthly, total).
// Daily request counts are recovered from request_log; token usage lives in
// the key_token_usage ledger, which is not pruned with request_log.
package limit

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/keys"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// Error describes a rate-limit rejection.
type Error struct {
	Err        *oai.Error
	RetryAfter int // seconds, >0 for RPM and daily/monthly token quota rejections
}

// Snapshot is a point-in-time view of a key's live limit counters.
type Snapshot struct {
	Inflight  int `json:"inflight"`
	RPMUsed   int `json:"rpm_used"`
	TodayUsed int `json:"today_used"`

	TokensToday int64 `json:"tokens_today"`
	TokensMonth int64 `json:"tokens_month"`
	TokensTotal int64 `json:"tokens_total"`
}

type keyState struct {
	inflight   int
	rpm        []time.Time
	day        string // only moves forward
	todayCount int
	loaded     int // todayCount as loaded from request_log
	// reserved counts admitted requests per day that are not in todayCount:
	// those in flight and, for a day other than `day`, those that finished
	// countable but may not be in request_log yet (pipeline writes the row
	// after release): ones that finished while the state was on another
	// day, and the day's in-memory completions when the state moves on.
	// Counting them again once their rows land only makes a past day
	// stricter. Kept per day so that a request of a past day never makes the
	// state forget the current day's requests in flight.
	reserved    map[string]int
	initialized bool

	tokToday int64
	tokMonth int64
	tokTotal int64
}

// Limiter enforces concurrency, RPM and RPD limits per API key.
type Limiter struct {
	db     *sql.DB
	mu     sync.Mutex
	states map[string]*keyState

	// ledgerMu orders token-ledger writes against ledger reloads. A charge
	// (ledger write + in-memory increment) is therefore either fully before
	// a reload's query, so the snapshot includes it, or fully after the
	// reload's assignment, so it adds on top; a stale snapshot can never
	// overwrite a live charge. Lock order: ledgerMu, then mu. mu is still
	// never held across database access.
	ledgerMu sync.Mutex
	// unsaved holds charges the ledger rejected (key → day → tokens), guarded
	// by ledgerMu. They are retried before every later charge and reload of
	// the key, and reloads add them on top of the ledger sums, so a failed
	// write never lets a reload forget usage. They are lost only if the
	// process exits before a retry succeeds.
	unsaved map[string]map[string]int64
	// charge is the prepared ledger write (see SetWriteDB).
	charge *store.Stmt
}

const chargeSQL = `INSERT INTO key_token_usage(key_id, day, tokens) VALUES(?,?,?)
		ON CONFLICT(key_id, day) DO UPDATE SET tokens = tokens + excluded.tokens`

// New creates a Limiter backed by db for daily count initialization.
func New(db *sql.DB) *Limiter {
	l := &Limiter{
		db:      db,
		states:  map[string]*keyState{},
		unsaved: map[string]map[string]int64{},
	}
	if db != nil {
		l.charge = store.NewStmt(db, chargeSQL)
	}
	return l
}

// SetWriteDB sends the per-request ledger charges through w, e.g. a
// store.OpenRelaxed handle on the same database. Call before use.
func (l *Limiter) SetWriteDB(w *sql.DB) {
	if l.db != nil && w != nil {
		l.charge = store.NewStmt(w, chargeSQL)
	}
}

// ensureDay loads keyID's counters for day unless its state is on day. The
// state only moves forward: for a day before the state's (a request whose
// time was taken before midnight and that reached Acquire after one of the
// next day) it returns that day's request_log count with past set and
// leaves the state alone.
func (l *Limiter) ensureDay(keyID, day string) (pastCount int, past bool, err error) {
	l.mu.Lock()
	ks := l.states[keyID]
	ready := ks != nil && ks.initialized && ks.day == day
	l.mu.Unlock()
	if ready {
		return 0, false, nil
	}

	// Never hold l.mu across database access.
	l.ledgerMu.Lock()
	defer l.ledgerMu.Unlock()
	l.flushUnsavedLocked(keyID)
	var count int
	var tokToday, tokMonth, tokTotal int64
	if l.db != nil {
		if err := l.db.QueryRow(`SELECT COUNT(*) FROM request_log WHERE key_id=? AND day=? AND admitted=1 AND status<500`, keyID, day).Scan(&count); err != nil {
			return 0, false, err
		}
		if err := l.db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN day=? THEN tokens END),0),
			COALESCE(SUM(CASE WHEN substr(day,1,7)=? THEN tokens END),0),
			COALESCE(SUM(tokens),0)
			FROM key_token_usage WHERE key_id=?`, day, day[:7], keyID).Scan(&tokToday, &tokMonth, &tokTotal); err != nil {
			return 0, false, err
		}
	}
	for d, t := range l.unsaved[keyID] {
		if d == day {
			tokToday += t
		}
		if d[:7] == day[:7] {
			tokMonth += t
		}
		tokTotal += t
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	ks = l.states[keyID]
	if ks == nil {
		ks = &keyState{reserved: map[string]int{}}
		l.states[keyID] = ks
	}
	if ks.initialized && day < ks.day {
		return count, true, nil
	}
	if !ks.initialized || ks.day != day {
		ks.leaveDay()
		ks.day = day
		ks.todayCount, ks.loaded = count, count
		ks.tokToday, ks.tokMonth, ks.tokTotal = tokToday, tokMonth, tokTotal
		ks.initialized = true
	}
	return 0, false, nil
}

// leaveDay prepares the state to move past its day: the day's completions
// counted in memory since the load become reservations of that day, and
// reservations of earlier days (no stragglers left) are dropped.
func (ks *keyState) leaveDay() {
	if !ks.initialized {
		return
	}
	for d := range ks.reserved {
		if d < ks.day {
			delete(ks.reserved, d)
		}
	}
	if done := ks.todayCount - ks.loaded; done > 0 {
		ks.reserved[ks.day] += done
	}
}

// Acquire checks concurrency → RPM → RPD → token quotas and admits one
// request if allowed. The caller must invoke release(countable, tokens) when
// the request completes; countable should be true when the final HTTP status
// is < 500, and tokens is the prompt + completion tokens the request used.
func (l *Limiter) Acquire(keyID string, lim keys.Limits, now time.Time) (func(countable bool, tokens int64), *Error) {
	day := now.Local().Format("2006-01-02")
	var ks *keyState
	var pastCount int
	var past bool
	for try := 0; ; try++ {
		var err error
		if pastCount, past, err = l.ensureDay(keyID, day); err != nil {
			return nil, &Error{Err: oai.Errorf(http.StatusInternalServerError, "limiter_error", "%v", err)}
		}
		l.mu.Lock()
		ks = l.states[keyID]
		if past || day >= ks.day {
			break
		}
		// another request moved the state past day between the two locks:
		// load day as a past day
		l.mu.Unlock()
		if try >= 2 {
			return nil, &Error{Err: oai.Errorf(http.StatusInternalServerError, "limiter_error", "day state changed during admission")}
		}
	}
	defer l.mu.Unlock()

	if !past && ks.day != day {
		// ensureDay just loaded this day; a rollover between the two locks
		// is reloaded on the next request.
		if len(ks.day) < 7 || ks.day[:7] != day[:7] {
			ks.tokMonth = 0
		}
		ks.leaveDay()
		ks.day = day
		ks.todayCount, ks.loaded = 0, 0
		ks.tokToday = 0
	}

	if lim.Concurrency > 0 && ks.inflight >= lim.Concurrency {
		return nil, &Error{
			Err: oai.Errorf(http.StatusTooManyRequests, "concurrency_limit_exceeded",
				"concurrency limit (%d) reached for key", lim.Concurrency),
		}
	}

	pruneRPM(ks, now)
	if lim.RPM > 0 && len(ks.rpm) >= lim.RPM {
		wait := ks.rpm[0].Add(time.Minute).Sub(now)
		sec := int((wait + time.Second - 1) / time.Second)
		if sec < 1 {
			sec = 1
		}
		return nil, &Error{
			Err: oai.Errorf(http.StatusTooManyRequests, "rate_limit_exceeded",
				"rate limit (%d rpm) exceeded for key; retry after %ds", lim.RPM, sec),
			RetryAfter: sec,
		}
	}

	used := ks.todayCount + ks.reserved[day]
	if past {
		used = pastCount + ks.reserved[day]
	}
	if lim.RPD > 0 && used >= lim.RPD {
		return nil, &Error{
			Err: oai.Errorf(http.StatusTooManyRequests, "daily_limit_exceeded",
				"daily request limit (%d) reached for key", lim.RPD),
		}
	}

	if e := tokenQuotaError(ks, lim, now); e != nil {
		return nil, e
	}

	ks.inflight++
	ks.rpm = append(ks.rpm, now)
	ks.reserved[day]++

	var once sync.Once
	return func(countable bool, tokens int64) {
		once.Do(func() {
			l.mu.Lock()
			if ks.inflight > 0 {
				ks.inflight--
			}
			switch {
			case ks.day == day:
				if ks.reserved[day] > 0 {
					ks.reserved[day]--
				}
				if countable {
					ks.todayCount++
				}
			case !countable && ks.reserved[day] > 0:
				// not in request_log's count either
				ks.reserved[day]--
			}
			if ks.reserved[day] == 0 {
				delete(ks.reserved, day)
			}
			l.mu.Unlock()
			if tokens <= 0 {
				return
			}
			l.ledgerMu.Lock()
			defer l.ledgerMu.Unlock()
			// Charge the day the request was admitted on, matching the
			// in-memory counters below.
			l.chargeLocked(keyID, day, tokens)
			l.mu.Lock()
			if ks.day == day {
				ks.tokToday += tokens
			}
			if len(ks.day) >= 7 && ks.day[:7] == day[:7] {
				ks.tokMonth += tokens
			}
			ks.tokTotal += tokens
			l.mu.Unlock()
		})
	}, nil
}

// chargeLocked records tokens for keyID on day in the ledger, first retrying
// earlier failed charges of the key. A charge the ledger rejects is kept in
// l.unsaved. Callers hold l.ledgerMu.
func (l *Limiter) chargeLocked(keyID, day string, tokens int64) {
	if l.db == nil {
		return
	}
	l.flushUnsavedLocked(keyID)
	if err := l.writeLedger(keyID, day, tokens); err != nil {
		slog.Warn("token ledger write failed; keeping charge in memory for retry",
			"key_id", keyID, "day", day, "tokens", tokens, "err", err)
		if l.unsaved[keyID] == nil {
			l.unsaved[keyID] = map[string]int64{}
		}
		l.unsaved[keyID][day] += tokens
	}
}

// flushUnsavedLocked retries keyID's failed charges, dropping each one the
// ledger accepts. Callers hold l.ledgerMu.
func (l *Limiter) flushUnsavedLocked(keyID string) {
	pending := l.unsaved[keyID]
	if l.db == nil || len(pending) == 0 {
		return
	}
	for d, t := range pending {
		if err := l.writeLedger(keyID, d, t); err != nil {
			return
		}
		delete(pending, d)
	}
	delete(l.unsaved, keyID)
}

func (l *Limiter) writeLedger(keyID, day string, tokens int64) error {
	_, err := l.charge.Exec(keyID, day, tokens)
	return err
}

// tokenQuotaError reports the first exhausted token quota, or nil.
func tokenQuotaError(ks *keyState, lim keys.Limits, now time.Time) *Error {
	local := now.Local()
	switch {
	case lim.TokensDaily > 0 && ks.tokToday >= lim.TokensDaily:
		next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
		return quotaErr("daily", ks.tokToday, lim.TokensDaily, next.Sub(local))
	case lim.TokensMonthly > 0 && ks.tokMonth >= lim.TokensMonthly:
		next := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, local.Location())
		return quotaErr("monthly", ks.tokMonth, lim.TokensMonthly, next.Sub(local))
	case lim.TokensTotal > 0 && ks.tokTotal >= lim.TokensTotal:
		return quotaErr("total", ks.tokTotal, lim.TokensTotal, 0)
	}
	return nil
}

func quotaErr(period string, used, limit int64, wait time.Duration) *Error {
	e := &Error{Err: oai.Errorf(http.StatusTooManyRequests, "token_quota_exceeded",
		"%s token quota exhausted for key: used %d of %d tokens", period, used, limit)}
	if wait > 0 {
		e.RetryAfter = int((wait + time.Second - 1) / time.Second)
		e.Err.Message += fmt.Sprintf("; resets in %ds", e.RetryAfter)
	}
	return e
}

// ResetTokens forgets all recorded token usage for keyID, so every token
// quota of the key starts again from zero.
func (l *Limiter) ResetTokens(keyID string) error {
	l.ledgerMu.Lock()
	defer l.ledgerMu.Unlock()
	if l.db != nil {
		if _, err := l.db.Exec(`DELETE FROM key_token_usage WHERE key_id=?`, keyID); err != nil {
			return err
		}
	}
	delete(l.unsaved, keyID)
	l.mu.Lock()
	if ks := l.states[keyID]; ks != nil {
		ks.tokToday, ks.tokMonth, ks.tokTotal = 0, 0, 0
	}
	l.mu.Unlock()
	return nil
}

// Snapshot returns live usage counters for keyID.
func (l *Limiter) Snapshot(keyID string, now time.Time) Snapshot {
	day := now.Local().Format("2006-01-02")
	pastCount, past, _ := l.ensureDay(keyID, day)

	l.mu.Lock()
	defer l.mu.Unlock()
	ks := l.states[keyID]
	if ks == nil {
		return Snapshot{}
	}
	pruneRPM(ks, now)
	todayUsed := 0
	var tokToday, tokMonth int64
	if ks.day == day {
		todayUsed = ks.todayCount + ks.reserved[day]
		tokToday = ks.tokToday
	} else if past {
		todayUsed = pastCount + ks.reserved[day]
	}
	if ks.day[:7] == day[:7] {
		tokMonth = ks.tokMonth
	}
	return Snapshot{
		Inflight:    ks.inflight,
		RPMUsed:     len(ks.rpm),
		TodayUsed:   todayUsed,
		TokensToday: tokToday,
		TokensMonth: tokMonth,
		TokensTotal: ks.tokTotal,
	}
}

func pruneRPM(ks *keyState, now time.Time) {
	cutoff := now.Add(-time.Minute)
	i := 0
	for i < len(ks.rpm) && !ks.rpm[i].After(cutoff) {
		i++
	}
	if i > 0 {
		copy(ks.rpm, ks.rpm[i:])
		ks.rpm = ks.rpm[:len(ks.rpm)-i]
	}
}
