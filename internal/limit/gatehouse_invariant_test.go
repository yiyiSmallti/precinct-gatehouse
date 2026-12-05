package limit

// 不变量（gatehouse-core）：INV-L1 并发上限；INV-L2 任意 60s 窗口内接纳数 ≤ RPM（单调时钟）；
// INV-L3 计数非负、release 幂等；INV-L4 单调时钟下 RPD 不超发。清单见 invariants/gatehouse-core.md。

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/keys"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// INV-L2 / INV-L4：随机的单调时间序列上（含跨午夜），对真实 Limiter 检查：
// 任意 (t-60s, t] 窗口内被接纳的请求数 ≤ RPM；任一自然日接纳数 ≤ RPD；
// 并发数 ≤ Concurrency；Snapshot 的计数从不为负。
func TestInvLimiterRandomMonotonic(t *testing.T) {
	r := rand.New(rand.NewSource(77))
	for trial := 0; trial < 300; trial++ {
		db, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		l := New(db)
		lim := keys.Limits{RPM: 1 + r.Intn(5), RPD: 1 + r.Intn(12), Concurrency: 1 + r.Intn(3)}
		now := time.Date(2026, 11, 30, 23, 58, 0, 0, time.Local)
		var admittedAt []time.Time
		perDay := map[string]int{}
		var open []func(bool, int64)
		for step := 0; step < 120; step++ {
			now = now.Add(time.Duration(r.Intn(20000)) * time.Millisecond)
			if len(open) > 0 && r.Intn(2) == 0 {
				i := r.Intn(len(open))
				open[i](true, 0)
				open[i](true, 0) // INV-L3：重复 release 无副作用
				open = append(open[:i], open[i+1:]...)
				continue
			}
			rel, lerr := l.Acquire("key_x", lim, now)
			if lerr != nil {
				continue
			}
			open = append(open, rel)
			admittedAt = append(admittedAt, now)
			perDay[now.Local().Format("2006-01-02")]++
			n := 0
			for _, a := range admittedAt {
				if a.After(now.Add(-time.Minute)) {
					n++
				}
			}
			if n > lim.RPM {
				t.Fatalf("trial %d: %d admitted in the last minute, rpm %d", trial, n, lim.RPM)
			}
			if len(open) > lim.Concurrency {
				t.Fatalf("trial %d: %d in flight, concurrency %d", trial, len(open), lim.Concurrency)
			}
			for d, c := range perDay {
				if c > lim.RPD {
					t.Fatalf("trial %d: %d admitted on %s, rpd %d", trial, c, d, lim.RPD)
				}
			}
			s := l.Snapshot("key_x", now)
			if s.Inflight < 0 || s.RPMUsed < 0 || s.TodayUsed < 0 {
				t.Fatalf("negative snapshot %+v", s)
			}
		}
		db.Close()
	}
}

// INV-L1：真并发下 inflight 不超过 Concurrency（-race 下跑）。
func TestInvLimiterConcurrencyBound(t *testing.T) {
	l := New(nil)
	lim := keys.Limits{Concurrency: 3}
	var mu sync.Mutex
	cur, peak := 0, 0
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				rel, err := l.Acquire("k", lim, time.Now())
				if err != nil {
					continue
				}
				mu.Lock()
				cur++
				if cur > peak {
					peak = cur
				}
				mu.Unlock()
				mu.Lock()
				cur--
				mu.Unlock()
				rel(true, 1)
			}
		}()
	}
	wg.Wait()
	if peak > lim.Concurrency {
		t.Fatalf("peak in-flight %d > %d", peak, lim.Concurrency)
	}
	if s := l.Snapshot("k", time.Now()); s.Inflight != 0 {
		t.Fatalf("inflight leaked: %+v", s)
	}
}
