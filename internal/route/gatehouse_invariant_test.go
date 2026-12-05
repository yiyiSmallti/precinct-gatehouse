package route

// 不变量（gatehouse-core）：INV-RT1 Decide 对相同输入确定（无分类器时）；INV-RT2 候选 ⊆ Members(group)
// （org 模式的 allowed 过滤以 Members 为准）；INV-RT3 候选无重复且都是 <provider>/<model>；
// INV-RT4 expand 在通过校验的配置上终止（嵌套至多一层）。清单见 invariants/gatehouse-core.md。

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
)

const routeCfg = `
listen: 127.0.0.1:0
mode: personal
providers:
  - name: a
    base_url: http://a.invalid/v1
    target: local
    models: [m1, m2, m3]
  - name: b
    base_url: http://b.invalid/v1
    target: external
    models: [x, y]
default_group: main
routing_groups:
  main:
    type: order
    members: [a/m1, b/x, pool]
    rules:
      - name: big
        tokens_gt: 50
        use: b/y
      - name: img
        has_image: true
        use: a/m3
      - name: batch
        source: batch
        use: pool
      - name: night
        time: "22:00-06:00"
        use: a/m2
  pool:
    type: usage
    members: [a/m2, b/y]
    weights: { a/m2: 2 }
  other:
    type: order
    members: [b/x, a/m1]
`

func newRouter(t *testing.T) *Router {
	t.Helper()
	cfg, err := config.Parse([]byte(routeCfg), "")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cfg, func(string) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, reg)
}

func randReq(r *rand.Rand) (oai.Object, Meta) {
	models := []string{"main", "auto", "", "pool", "other"}
	text := strings.Repeat("词", r.Intn(400))
	content := any(text)
	if r.Intn(3) == 0 {
		content = []any{map[string]any{"type": "text", "text": text}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}}}
	}
	req := oai.Object{"model": models[r.Intn(len(models))], "messages": []any{map[string]any{"role": "user", "content": content}}}
	srcs := []string{"", "batch", "ide"}
	now := time.Date(2026, 12, 5, r.Intn(24), r.Intn(60), 0, 0, time.Local)
	return req, Meta{Source: srcs[r.Intn(len(srcs))], Session: fmt.Sprint(r.Intn(3)), DataClass: "internal", Now: now}
}

func TestInvDecideDeterministicAndWithinMembers(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	for it := 0; it < 3000; it++ {
		req, meta := randReq(r)
		r1, r2 := newRouter(t), newRouter(t)
		d1, err1 := r1.Decide(context.Background(), oai.Clone(req).(map[string]any), meta)
		d2, err2 := r2.Decide(context.Background(), oai.Clone(req).(map[string]any), meta)
		if (err1 == nil) != (err2 == nil) || !reflect.DeepEqual(d1.Candidates, d2.Candidates) || d1.Rule != d2.Rule {
			t.Fatalf("INV-RT1 nondeterministic: %+v vs %+v", d1, d2)
		}
		// 同一路由器再次决策（命中回合缓存）候选不变
		d3, _ := r1.Decide(context.Background(), oai.Clone(req).(map[string]any), meta)
		if !reflect.DeepEqual(d1.Candidates, d3.Candidates) {
			t.Fatalf("turn cache changed candidates: %v vs %v", d1.Candidates, d3.Candidates)
		}
		if d1.Group == "" {
			continue
		}
		members := map[string]bool{}
		for _, m := range r1.Members(d1.Group) {
			members[m] = true
		}
		seen := map[string]bool{}
		for _, c := range d1.Candidates {
			if !members[c] {
				t.Fatalf("INV-RT2 candidate %q outside Members(%s)=%v", c, d1.Group, r1.Members(d1.Group))
			}
			if seen[c] {
				t.Fatalf("INV-RT3 duplicate candidate %q in %v", c, d1.Candidates)
			}
			seen[c] = true
			if _, _, ok := r1.reg.Lookup(c); !ok {
				t.Fatalf("INV-RT3 candidate %q is not a provider model", c)
			}
		}
	}
}

// INV-RT5：IsGroup 与“<provider>/<model>”互斥（组名不含 '/'，由配置校验保证），因此
// token scope 里的组白名单与模型白名单不会互相放行。
func TestInvGroupAndModelNamespacesDisjoint(t *testing.T) {
	rt := newRouter(t)
	for name := range rt.cfg.RoutingGroups {
		if strings.Contains(name, "/") {
			t.Fatalf("group %q contains '/'", name)
		}
	}
	bad := "routing_groups:\n  a/b:\n    type: order\n    members: [a/m1]\n"
	if _, err := config.Parse([]byte(strings.Replace(routeCfg, "routing_groups:\n", bad, 1)), ""); err == nil {
		t.Fatalf("config with a '/' group name accepted")
	}
}
