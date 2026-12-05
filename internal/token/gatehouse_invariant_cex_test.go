//go:build invariants_cex

package token

// 反例 CEX-T1。运行：go test -tags invariants_cex ./internal/token/ -run TestCex -v

import (
	"errors"
	"testing"
	"time"
)

// Issue 只在 ttl > 0 时写 exp；负的 ttl（例如 `gatehouse token issue --ttl -1h`，flag.Duration
// 接受负值且 CLI 只把 0 换成默认值）签出的是永不过期的令牌（exp=0），与“短时效令牌”相反。
// 期望：负 ttl 被拒绝或签出即过期的令牌。
func TestCexNegativeTTLNeverExpires(t *testing.T) {
	is, done := newTestIssuer(t)
	defer done()
	tok, c, err := is.Issue("ops", -time.Hour, Scope{})
	if err != nil {
		return // 拒绝负 ttl 即视为修复
	}
	is.now = func() time.Time { return time.Now().Add(100 * 365 * 24 * time.Hour) }
	if _, err := is.Verify(tok); !errors.Is(err, ErrExpired) {
		t.Fatalf("token issued with ttl=-1h still valid 100 years later (exp=%d, err=%v)", c.ExpiresAt, err)
	}
}
