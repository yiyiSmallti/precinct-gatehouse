//go:build invariants_cex

package tiered

// 反例测试：每个测试在当前代码上**应当失败**，失败信息即反例。
// 运行：go test -tags invariants_cex -run InvariantCEX -count=1 ./internal/tiered/
//
// 其余 CEX-T1..T5、T7 已修复并移到 starter_cache_invariant_fixed_test.go。
// CEX-T6 的修复在配置校验（internal/config validateTiered：max_safe_input 不得随 tier 升高而降低），
// 本测试直接构造 resolvedBackend、绕过了配置校验，因此保留在此；修复后的不变量
// （“通过配置校验的配置下 tier 随输入长度单调”）由 TestInvariant_TierMonotoneUnderValidatedConfig 验证。

import (
	"testing"
)

// CEX-T6：配置校验不约束 tier 与 max_safe_input / promote_at 的单调关系；
// 在通过 config.Validate 的配置下，请求变长反而被路由到更低的 tier。
func TestInvariantCEX_TierNotMonotoneUnderValidConfig(t *testing.T) {
	mk := func(id string, tier, promote, safe int) resolvedBackend {
		st := &BackendState{}
		st.healthy.Store(true)
		return resolvedBackend{cfg: BackendConfig{ID: id, Tier: tier, PromoteAt: promote, MaxSafeInput: safe}, state: st}
	}
	bs := []resolvedBackend{mk("t1", 1, 100, 500), mk("t2", 2, 1000, 150)}
	small, _, _ := selectResolvedBackend(nil, bs, 1<<30, 4, 0, &RequestAnalysis{TotalEst: 120}, nil)
	large, reason, _ := selectResolvedBackend(nil, bs, 1<<30, 4, 0, &RequestAnalysis{TotalEst: 200}, nil)
	if small.cfg.Tier > large.cfg.Tier {
		t.Fatalf("INV-T-06' violated: est=120 -> tier %d, est=200 -> tier %d (%s)", small.cfg.Tier, large.cfg.Tier, reason)
	}
}
