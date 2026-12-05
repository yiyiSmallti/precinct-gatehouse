package token

// 不变量（gatehouse-core）：INV-T1 签发→校验往返；INV-T2 过期边界（now >= exp 即过期，exp-1 仍有效）；
// INV-T3 任何被接受的令牌字节上等于某个已签发令牌（签名不可绕过，畸形输入不 panic）；
// INV-T4 吊销立即生效。清单见 invariants/gatehouse-core.md。

import (
	"errors"
	"math/rand"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

func newTestIssuer(t testing.TB) (*Issuer, func()) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	is, err := NewIssuer(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	return is, func() { db.Close() }
}

func TestInvTokenRoundTripAndExpiryBoundary(t *testing.T) {
	is, done := newTestIssuer(t)
	defer done()
	base := time.Unix(1_800_000_000, 0)
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 300; i++ {
		is.now = func() time.Time { return base }
		ttl := time.Duration(1+r.Intn(100000)) * time.Second
		scope := Scope{Groups: []string{"g"}, Models: []string{"p/m"}, MaxTokens: int64(r.Intn(1000)), DataClass: DataClasses[r.Intn(3)]}
		tok, c, err := is.Issue("n", ttl, scope)
		if err != nil {
			t.Fatal(err)
		}
		got, err := is.Verify(tok)
		if err != nil || got.ID != c.ID || got.ExpiresAt != c.ExpiresAt || got.Scope.DataClass != scope.DataClass {
			t.Fatalf("round trip: %+v %v", got, err)
		}
		exp := time.Unix(c.ExpiresAt, 0)
		is.now = func() time.Time { return exp.Add(-time.Nanosecond) }
		if _, err := is.Verify(tok); err != nil {
			t.Fatalf("valid 1ns before exp: %v", err)
		}
		is.now = func() time.Time { return exp }
		if _, err := is.Verify(tok); !errors.Is(err, ErrExpired) {
			t.Fatalf("not expired at exp: %v", err)
		}
	}
}

func TestInvTokenRevocation(t *testing.T) {
	is, done := newTestIssuer(t)
	defer done()
	tok, c, err := is.Issue("alice", time.Hour, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := is.Revoke(c.ID); err != nil || n != 1 {
		t.Fatalf("revoke: %d %v", n, err)
	}
	if _, err := is.Verify(tok); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked token accepted: %v", err)
	}
}

// INV-T3：对合法令牌做随机变异（翻字节、截断、拼接、换前缀），被接受的输入必须与原令牌逐字节相同。
func FuzzInvTokenVerify(f *testing.F) {
	is, done := newTestIssuer(f)
	f.Cleanup(done)
	tok, _, err := is.Issue("n", time.Hour, Scope{})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(tok)
	f.Add(tok + ".")
	f.Add(Prefix + ".")
	f.Add("")
	f.Add(Prefix)
	f.Fuzz(func(t *testing.T, s string) {
		if _, err := is.Verify(s); err == nil && s != tok {
			t.Fatalf("accepted forged token %q", s)
		}
	})
}

func TestInvTokenMutationsRejected(t *testing.T) {
	is, done := newTestIssuer(t)
	defer done()
	tok, _, err := is.Issue("n", time.Hour, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(9))
	for i := 0; i < 20000; i++ {
		b := []byte(tok)
		switch r.Intn(4) {
		case 0:
			b[r.Intn(len(b))] ^= byte(1 + r.Intn(255))
		case 1:
			b = b[:r.Intn(len(b))]
		case 2:
			b = append(b, byte(r.Intn(256)))
		case 3:
			j := r.Intn(len(b))
			b = append(b[:j:j], b[j+1:]...)
		}
		s := string(b)
		if _, err := is.Verify(s); err == nil && s != tok {
			t.Fatalf("mutation accepted: %q", s)
		}
	}
}

// INV-T5：Scope.AllowsModel 在受限 scope 下是精确成员判定：被放行的名字必须逐字节出现在
// 对应白名单里（不存在前缀、大小写、空白绕过）。
func TestInvAllowsModelExact(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	al := []string{"p/m", "P/m", "p/m ", "p/m/x", "p", "/m", "main", "Main", "mai", "main\x00", "ｍain", ""}
	for i := 0; i < 20000; i++ {
		s := Scope{Models: []string{al[r.Intn(len(al))]}, Groups: []string{al[r.Intn(len(al))]}}
		x := al[r.Intn(len(al))]
		g := r.Intn(2) == 0
		if !s.AllowsModel(x, g) {
			continue
		}
		list := s.Models
		if g {
			list = s.Groups
		}
		ok := false
		for _, m := range list {
			ok = ok || m == x
		}
		if !ok {
			t.Fatalf("AllowsModel(%q, %v) true for %+v", x, g, s)
		}
	}
}
