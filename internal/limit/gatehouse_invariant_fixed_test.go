package limit

// 反例 CEX-L1（TLA+ 规格 invariants/proofs/gatehouse-core/limit/LimiterDay.tla 给出轨迹，
// 此处在真实代码上复现）。已修复（keyState 按天记录预留、状态日期只前进），转为普通测试：
// go test ./internal/limit/ -run TestCex -v

import (
	"math/rand"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/keys"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// 午夜前后的两个并发请求：pipeline 在进入 Acquire 之前就求值 time.Now()，所以一个在
// 23:59:59 捕获时间、稍后才进入 Acquire 的请求会让 ensureDay 把 keyState 切回前一天；
// 再回到新的一天时 ensureDay 从 request_log 重新加载计数并把 todayReserved 清零——
// 新一天里仍在途的请求被“忘掉”，RPD 超发。
func TestCexRPDOverAdmitAcrossMidnight(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l := New(db)
	lim := keys.Limits{RPD: 1}
	day2a := time.Date(2026, 12, 1, 0, 0, 1, 0, time.Local)
	late := time.Date(2026, 11, 30, 23, 59, 59, 0, time.Local) // 午夜前捕获、晚到的请求
	day2b := time.Date(2026, 12, 1, 0, 0, 2, 0, time.Local)

	if _, e := l.Acquire("key_x", lim, day2a); e != nil { // 12-01 第 1 个请求，仍在途
		t.Fatal(e.Err)
	}
	if _, e := l.Acquire("key_x", lim, late); e != nil { // 11-30 的请求（当日首个，合法）
		t.Fatal(e.Err)
	}
	if _, e := l.Acquire("key_x", lim, day2b); e == nil { // 12-01 第 2 个请求：期望被 RPD=1 拒绝
		t.Fatalf("RPD=1 but a second request was admitted on 2026-12-01 while the first is still in flight")
	}
}

// INV-L6 的随机补充（修复后）：请求时间在锁外取，所以进入 Acquire 的时间可以比前一个
// 请求更早（午夜附近前后交错）；release 后按 pipeline 的顺序再写 request_log。
// 检查：任一自然日里“已接纳且仍在途或以可计数状态结束”的请求数 ≤ RPD。
func TestInvLimiterRPDInterleavedMidnight(t *testing.T) {
	r := rand.New(rand.NewSource(61))
	midnight := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	for trial := 0; trial < 200; trial++ {
		db, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		l := New(db)
		lim := keys.Limits{RPD: 1 + r.Intn(4)}
		type req struct {
			rel func(bool, int64)
			at  time.Time
		}
		var open []req
		counted := map[string]int{} // day -> in flight or finished countable
		for step := 0; step < 60; step++ {
			if len(open) > 0 && r.Intn(2) == 0 {
				i := r.Intn(len(open))
				q := open[i]
				open = append(open[:i], open[i+1:]...)
				countable := r.Intn(3) != 0
				q.rel(countable, 0)
				status := 200
				if !countable {
					status = 502
					counted[q.at.Format("2006-01-02")]--
				}
				if _, err := db.Exec(`INSERT INTO request_log(request_id, ts, day, key_id, status, admitted) VALUES(?,?,?,?,?,1)`,
					"r", q.at.Unix(), q.at.Format("2006-01-02"), "key_x", status); err != nil {
					t.Fatal(err)
				}
				continue
			}
			at := midnight.Add(time.Duration(r.Intn(8)-4) * time.Second)
			rel, lerr := l.Acquire("key_x", lim, at)
			if lerr != nil {
				continue
			}
			open = append(open, req{rel, at})
			d := at.Format("2006-01-02")
			if counted[d]++; counted[d] > lim.RPD {
				t.Fatalf("trial %d step %d: %d counted requests admitted on %s, rpd %d", trial, step, counted[d], d, lim.RPD)
			}
		}
		db.Close()
	}
}
