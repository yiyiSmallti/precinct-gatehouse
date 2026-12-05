package pipeline

import (
	"strings"
	"testing"
)

// INV-O1 的单元层补充：OrgPrincipalID 在小字母表上穷举是单射，且不含 '/' 与 NUL 的名字
// 保持历史格式 org:<tenant>/<user>（已有计量与持久化 vault 桶不受影响），其余名字的 ID 不含 '/'，
// 因而不会等于任何历史 ID。
func TestOrgPrincipalIDInjective(t *testing.T) {
	alphabet := []string{"a", "/", "%", "|", "\x00", "2", "F"}
	var names []string
	var gen func(prefix string, n int)
	gen = func(prefix string, n int) {
		names = append(names, prefix)
		if n == 0 {
			return
		}
		for _, c := range alphabet {
			gen(prefix+c, n-1)
		}
	}
	gen("", 3)
	seen := map[string][2]string{}
	for _, tn := range names {
		for _, u := range names {
			id := OrgPrincipalID(tn, u)
			if prev, ok := seen[id]; ok {
				t.Fatalf("OrgPrincipalID(%q, %q) = OrgPrincipalID(%q, %q) = %q", tn, u, prev[0], prev[1], id)
			}
			seen[id] = [2]string{tn, u}
			clean := !strings.ContainsAny(tn+u, "/\x00")
			if clean && id != "org:"+tn+"/"+u {
				t.Fatalf("clean pair (%q, %q) changed id: %q", tn, u, id)
			}
			if !clean && strings.Contains(id, "/") {
				t.Fatalf("escaped id %q for (%q, %q) contains '/'", id, tn, u)
			}
		}
	}
}
