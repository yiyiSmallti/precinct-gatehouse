//go:build invariants_cex

package e2e

// 反例 CEX-O1（gatehouse-core）：org 模式把主体 ID 拼成 "org:" + tenant + "/" + user，
// 租户名或用户名含 '/' 时不同 (tenant, user) 得到同一个 ID。vault 桶键 = ID + "\x00" + 会话，
// 于是两个租户共用占位符映射：B 只要在回复里出现 A 的占位符就会被回填成 A 的原值；
// 审计 token_id、计量 token_id 也串在一起。
// 运行：go test -tags invariants_cex ./e2e/ -run TestCexOrgPrincipalIDCollision -v

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

const orgIsoConfig = `
listen: {{LISTEN}}
mode: org
providers:
  - name: cloud
    base_url: %s
    target: external
    models: [strong]
default_group: default
routing_groups:
  default:
    type: order
    members: [cloud/strong]
plugins:
  - name: cloister
    kind: auth_policy
    path: {{FAKEPLUGIN}}
    args: [policy, "{{DIR}}/tokens.json"]
redaction:
  mode_by_target: { local: audit, external: mask }
`

const orgIsoTokens = `{
  "tok-a":       {"tenant": "acme/eng", "user": "bob",     "data_class": "internal", "allowed_groups": ["default"]},
  "tok-b":       {"tenant": "acme",     "user": "eng/bob", "data_class": "internal", "allowed_groups": ["default"]},
  "tok-control": {"tenant": "acme",     "user": "carol",   "data_class": "internal", "allowed_groups": ["default"]}
}`

func TestCexOrgPrincipalIDCollision(t *testing.T) {
	cloud := startFake(t, "cloud")
	g := startGateway(t, fmt.Sprintf(orgIsoConfig, cloud.URL), map[string]string{"tokens.json": orgIsoTokens})
	sess := map[string]string{"X-Gatehouse-Session": "s1"}

	// A 发出含手机号的请求；外部模型只看到占位符
	r := g.Chat(t, "tok-a", map[string]any{"model": "default", "messages": msgs("user", "我的电话 13800138000")}, sess)
	if r.Status != 200 {
		t.Fatalf("A: %d %s", r.Status, r.Raw)
	}
	reqs := cloud.Requests()
	ph := regexp.MustCompile(`\{\{PHONE_[a-z2-7]{8}\}\}`).FindString(string(reqs[len(reqs)-1]))
	if ph == "" {
		t.Fatalf("no placeholder upstream: %s", reqs[len(reqs)-1])
	}

	// 对照：另一个用户（ID 不冲突）发送同一个占位符文本，不会被回填
	r = g.Chat(t, "tok-control", map[string]any{"model": "default", "messages": msgs("user", "echo "+ph)}, sess)
	if strings.Contains(r.Content(), "13800138000") {
		t.Fatalf("control user got A's value: %q", r.Content())
	}

	// B（另一个租户）发送同一个占位符文本：回复里出现了 A 的原值
	r = g.Chat(t, "tok-b", map[string]any{"model": "default", "messages": msgs("user", "echo "+ph)}, sess)
	leaked := strings.Contains(r.Content(), "13800138000")

	recs, _ := g.AuditRecords(t)
	ids := map[string]string{}
	for _, rec := range recs {
		ids[fmt.Sprint(rec["tenant"])+"|"+fmt.Sprint(rec["user"])] = fmt.Sprint(rec["token_id"])
	}
	if leaked || ids["acme/eng|bob"] == ids["acme|eng/bob"] {
		t.Fatalf("tenant isolation broken: B's reply restored A's value=%v (%q); audit token_id A=%q B=%q",
			leaked, r.Content(), ids["acme/eng|bob"], ids["acme|eng/bob"])
	}
}
