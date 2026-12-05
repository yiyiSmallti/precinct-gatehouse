//go:build invariants_cex

package limit

// 反例 CEX-L1（TLA+ 规格 invariants/proofs/gatehouse-core/limit/LimiterDay.tla 给出轨迹，
// 此处在真实代码上复现）。运行：go test -tags invariants_cex ./internal/limit/ -run TestCex -v

import (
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
