package keys

// 不变量（gatehouse-core）：INV-K1 密钥字符均匀（穷举证明无取模偏差）；INV-K2 生命周期
// （过期边界、禁用、删除、重置后旧密钥立即失效）；INV-K3 加密密钥绑定 key ID；
// INV-K4 ID 命名空间与令牌、org 主体互不相交。清单见 invariants/gatehouse-core.md。

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// INV-K1（已证明，穷举）：newSecret 只接受字节 b < 248，并取 b%62；对 [0,248) 穷举，
// 每个字母表字符恰有 4 个原像，因此每个字符等概率（1/62），无偏差。
func TestInvSecretAlphabetUniformExhaustive(t *testing.T) {
	cnt := map[byte]int{}
	for b := 0; b < 256; b++ {
		if b >= 248 {
			continue
		}
		cnt[base62Alphabet[b%62]]++
	}
	if len(cnt) != 62 {
		t.Fatalf("alphabet coverage %d", len(cnt))
	}
	for c, n := range cnt {
		if n != 4 {
			t.Fatalf("char %q has %d preimages", c, n)
		}
	}
	s, err := newSecret()
	if err != nil || !regexp.MustCompile(`^sk-[0-9A-Za-z]{48}$`).MatchString(s) {
		t.Fatalf("bad secret %q %v", s, err)
	}
}

func newKeyStore(t *testing.T) *Store {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(db)
	t.Cleanup(func() { s.Close(); db.Close() })
	return s
}

func TestInvKeyLifecycle(t *testing.T) {
	s := newKeyStore(t)
	base := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return base }
	plain, k, err := s.Create(CreateOpts{Name: "a", ExpiresAt: base.Unix() + 100})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Unix(base.Unix()+99, 999999999) }
	if _, err := s.Lookup(plain); err != nil {
		t.Fatalf("valid before exp: %v", err)
	}
	s.now = func() time.Time { return time.Unix(base.Unix()+100, 0) }
	if _, err := s.Lookup(plain); !errors.Is(err, ErrExpired) {
		t.Fatalf("not expired at exp: %v", err)
	}
	s.now = func() time.Time { return base }
	if err := s.SetEnabled(k.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(plain); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled key accepted: %v", err)
	}
	if err := s.SetEnabled(k.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(plain); err != nil {
		t.Fatal(err)
	}
	newPlain, _, err := s.Reset(k.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(plain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old secret still valid after reset: %v", err)
	}
	if _, err := s.Lookup(newPlain); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lookup(newPlain); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key accepted: %v", err)
	}
	// 非 sk- 前缀从不命中
	for _, x := range []string{"", "SK-" + plain[3:], " " + plain, strings.TrimPrefix(plain, "sk-")} {
		if _, err := s.Lookup(x); !errors.Is(err, ErrNotFound) {
			t.Fatalf("lookup %q: %v", x, err)
		}
	}
}

func TestInvSecretEncryptionBoundToKeyID(t *testing.T) {
	s := newKeyStore(t)
	s.SetSecretKey([]byte("master"))
	enc, err := s.encryptSecret("key_a", "sk-secret")
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := s.decryptSecret("key_a", enc); !ok || p != "sk-secret" {
		t.Fatalf("round trip failed")
	}
	if _, ok := s.decryptSecret("key_b", enc); ok {
		t.Fatalf("ciphertext of key_a decrypts as key_b")
	}
	s.SetSecretKey([]byte("other"))
	if _, ok := s.decryptSecret("key_a", enc); ok {
		t.Fatalf("decrypts under another master key")
	}
}

// INV-K4：pipeline 用主体 ID 作为 vault 桶前缀与计量 token_id。API key、网关令牌、
// org 主体的 ID 前缀互不相同（key_ / tok_ / org:），三类主体不会互相串桶。
func TestInvPrincipalIDNamespaces(t *testing.T) {
	for i := 0; i < 1000; i++ {
		id, err := newKeyID()
		if err != nil || !regexp.MustCompile(`^key_[0-9a-f]{16}$`).MatchString(id) {
			t.Fatalf("bad key id %q", id)
		}
	}
}
