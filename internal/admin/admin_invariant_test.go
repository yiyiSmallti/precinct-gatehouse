package admin

// 隐式不变量审查（区域 gatehouse-tiered-admin）——admin 包中会通过的不变量测试。
// 清单：invariants/gatehouse-tiered-admin.md

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

type invRoute struct {
	pattern string
	guarded bool
}

// 从 admin.go 的 routes() 中提取全部 HandleFunc 注册，以及第二个参数是否为 s.guard(...)。
func invParseRoutes(t testing.TB) []invRoute {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "admin.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []invRoute
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") || len(call.Args) != 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok {
			t.Fatalf("non-literal route pattern at %v", fset.Position(call.Pos()))
		}
		pat, _ := strconv.Unquote(lit.Value)
		guarded := false
		if c2, ok := call.Args[1].(*ast.CallExpr); ok {
			if s2, ok := c2.Fun.(*ast.SelectorExpr); ok && s2.Sel.Name == "guard" {
				guarded = true
			}
		}
		out = append(out, invRoute{pattern: pat, guarded: guarded})
		return true
	})
	return out
}

// 公开路由白名单（无需会话）。新增任何不在此列且未包 guard 的路由都会让 INV-A-01 失败。
var invPublicRoutes = map[string]bool{
	"GET /auth/callback":           true, // OAuth 回调只允许回环地址，校验一次性 state 和发起浏览器的专属 Cookie。绑定仍需管理员会话。
	"GET /zcode/callback":          true, // ZCode 登录后的落地页：无输入、无凭据，仅提示回到管理台。
	"GET /":                        true,
	"GET /admin":                   true,
	"GET /admin/":                  true, // 内嵌静态资源
	"POST /admin/api/login":        true,
	"GET /admin/api/setup":         true,
	"POST /admin/api/setup":        true, // 需一次性 setup code + X-Gatehouse-Admin
	"GET /admin/api/branding":      true,
	"GET /admin/api/branding/logo": true,
}

func invServer(t testing.TB) (*Server, *sql.DB) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := SetPassword(db, "admin", "password-123"); err != nil {
		t.Fatal(err)
	}
	return New(Deps{DB: db}), db
}

func invLogin(t testing.TB, srv http.Handler, remote, xff string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"username":"admin","password":"password-123"}`))
	if remote != "" {
		req.RemoteAddr = remote
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			return rec.Code, c.Value
		}
	}
	return rec.Code, ""
}

func concretePath(pat string) (method, path string) {
	method, path, _ = strings.Cut(pat, " ")
	repl := map[string]string{"{id}": "1", "{section}": "general", "{name}": "p", "{provider}": "p", "{hash}": "abc", "{kind}": "token"}
	for k, v := range repl {
		path = strings.ReplaceAll(path, k, v)
	}
	return method, path
}

// INV-A-01：除白名单外，所有 /admin/api/* 路由都经过 guard（静态检查）；
// 且对每个受保护路由：无 cookie -> 401，伪造 cookie -> 401，有效会话但非 GET 且缺 X-Gatehouse-Admin -> 403（动态检查）。
func TestInvariant_AllAdminRoutesGuarded(t *testing.T) {
	routes := invParseRoutes(t)
	if len(routes) < 50 {
		t.Fatalf("route extraction looks wrong: %d routes", len(routes))
	}
	srv, _ := invServer(t)
	_, tok := invLogin(t, srv, "", "")
	if tok == "" {
		t.Fatal("login failed")
	}
	guarded := 0
	for _, r := range routes {
		if !r.guarded {
			if !invPublicRoutes[r.pattern] {
				t.Errorf("route %q is not wrapped in s.guard and not in the public allow-list", r.pattern)
			}
			continue
		}
		guarded++
		method, path := concretePath(r.pattern)
		for _, cookie := range []string{"", "forged-" + strings.Repeat("0", 56)} {
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.Header.Set("X-Gatehouse-Admin", "1")
			if cookie != "" {
				req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with cookie=%q -> %d, want 401", r.pattern, cookie, rec.Code)
			}
		}
		if method != http.MethodGet && method != http.MethodHead {
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s with session but without X-Gatehouse-Admin -> %d, want 403", r.pattern, rec.Code)
			}
		}
	}
	// 未注册的 /admin/api 路径不会落到静态文件处理器以外的东西上
	for _, p := range []string{"/admin/api/../api/config", "/admin/api/unknown", "/admin/%2e%2e/admin.go"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Path = p
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "\"raw\"") {
			t.Errorf("%s leaked config", p)
		}
	}
	t.Logf("%d routes, %d guarded, %d public", len(routes), guarded, len(routes)-guarded)
}

// INV-A-02：多租户隔离——不适用的证据：管理端只有一个账号（settings 表 admin_user/admin_pass），
// guard 只返回该用户名，没有 org/租户维度；任何有效会话对全部资源有同等权限。这里固化“会话用户 == 唯一管理员”。
func TestInvariant_SingleAdminPrincipal(t *testing.T) {
	srv, db := invServer(t)
	_, tok := invLogin(t, srv, "", "")
	req := httptest.NewRequest(http.MethodGet, "/admin/api/me", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var me map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	u, _ := getSetting(db, "admin_user")
	if me["username"] != u {
		t.Fatalf("session principal %q != sole admin %q", me["username"], u)
	}
}

// ---------- INV-A-03：配置往返 Parse -> RawCopy -> MarshalRaw -> Parse 不变 ----------

const invRichYAML = `
listen: 127.0.0.1:0
mode: personal
max_body_mb: 64
providers:
  - name: p
    base_url: http://127.0.0.1:18080/v1
    key_ref: env:X_KEY
    models: [m1, "yes", "007", "1e3", "null"]
    timeout: 90s
    system_prompt: "line1\nline2: with colon # and hash"
    pricing: {m1: {input: 0.5, output: 1.25}}
    extra_body: {temperature: 0.2, seed: 42, nested: {a: [1, "2", true, null]}, "on": "off"}
    tiered:
      mode: active
      zh_think_anchor: false
      backends:
        - {id: b1, url: "http://127.0.0.1:1", tier: 1, max_safe_input: 1000, promote_at: 900}
      starter_cache: {enabled: true, canonicalize_tools: false, min_hits: 3}
routing_groups:
  main:
    type: usage
    members: [p/m1]
    weights: {p/m1: 2.5}
    classifier_timeout: 1500ms
default_group: main
model_aliases:
  - {match: "gpt-*", use: main}
redaction:
  mode_by_target: {local: audit, external: mask}
  categories: {phone: mask}
  fail_closed: false
  vault_ttl: 36h
  terms: ["~", "'quoted'", "- dash"]
admin:
  listen: 127.0.0.1:7789
  idle_timeout: -1s
updater:
  enabled: true
  source: github
  github_repo: owner/repo
  interval: 6h
  fallback_dns: []
  require_signature: false
`

func invRawJSON(t testing.TB, c *config.Config) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInvariant_ConfigMarshalRawRoundTrip(t *testing.T) {
	for i, src := range []string{config.Sample, invRichYAML} {
		c1, err := config.Parse([]byte(src), "x.yaml")
		if err != nil {
			t.Fatalf("case %d parse: %v", i, err)
		}
		raw1 := c1.RawCopy()
		y, err := config.MarshalRaw(raw1)
		if err != nil {
			t.Fatal(err)
		}
		c2, err := config.Parse(y, "x.yaml")
		if err != nil {
			t.Fatalf("case %d: MarshalRaw output does not re-parse: %v\n%s", i, err, y)
		}
		if a, b := invRawJSON(t, raw1), invRawJSON(t, c2.RawCopy()); a != b {
			t.Fatalf("case %d raw round trip differs:\n%s\n%s", i, a, b)
		}
		y2, _ := config.MarshalRaw(c2.RawCopy())
		if !bytes.Equal(y, y2) {
			t.Fatalf("case %d MarshalRaw not idempotent", i)
		}
	}
}

// INV-A-04：GET /admin/api/config 返回的 raw 原样 PUT 回各 section，配置不变（往返一致、可被 config 包重新解析）。
func invLiveServer(t *testing.T, yamlBody string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := SetPassword(db, "admin", "password-123"); err != nil {
		t.Fatal(err)
	}
	mgr, _ := newTestLiveManager(t, dir, yamlBody, func(string) (string, error) { return "k", nil })
	srv := New(Deps{DB: db, Live: mgr})
	_, tok := invLogin(t, srv, "", "")
	if tok == "" {
		t.Fatal("login failed")
	}
	return srv, tok
}

func invDo(t testing.TB, srv http.Handler, tok, method, path string, body any) (int, map[string]json.RawMessage) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: tok})
	req.Header.Set("X-Gatehouse-Admin", "1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var out map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func invSectionsFromRaw(t testing.TB, raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	general, _ := json.Marshal(map[string]json.RawMessage{
		"max_body_mb": m["max_body_mb"], "request_log_days": m["request_log_days"], "tokens": m["tokens"],
		"listen": m["listen"], "admin": m["admin"], "meter": m["meter"], "audit": m["audit"],
	})
	routing, _ := json.Marshal(map[string]json.RawMessage{"routing_groups": m["routing_groups"], "default_group": m["default_group"]})
	nz := func(r json.RawMessage, def string) json.RawMessage {
		if len(r) == 0 {
			return json.RawMessage(def)
		}
		return r
	}
	return map[string]json.RawMessage{
		"providers": nz(m["providers"], "[]"),
		"routing":   routing,
		"aliases":   nz(m["model_aliases"], "[]"),
		"redaction": nz(m["redaction"], "{}"),
		"general":   general,
		"updater":   nz(m["updater"], "{}"),
	}
}

func TestInvariant_ConfigGetPutSectionsIdempotent(t *testing.T) {
	srv, tok := invLiveServer(t, invRichYAML)
	code, got := invDo(t, srv, tok, http.MethodGet, "/admin/api/config", nil)
	if code != 200 {
		t.Fatalf("GET config %d", code)
	}
	var hash string
	_ = json.Unmarshal(got["hash"], &hash)
	before := got["raw"]
	code, res := invDo(t, srv, tok, http.MethodPut, "/admin/api/config/sections", map[string]any{"base_hash": hash, "sections": invSectionsFromRaw(t, before)})
	if code != 200 {
		t.Fatalf("PUT sections -> %d %s", code, res)
	}
	_, after := invDo(t, srv, tok, http.MethodGet, "/admin/api/config", nil)
	var a, b any
	_ = json.Unmarshal(before, &a)
	_ = json.Unmarshal(after["raw"], &b)
	if !reflect.DeepEqual(a, b) {
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		t.Fatalf("GET->PUT changed config:\nbefore=%s\nafter =%s", ab, bb)
	}
	_, yr := invDo(t, srv, tok, http.MethodGet, "/admin/api/config/yaml", nil)
	var y string
	_ = json.Unmarshal(yr["yaml"], &y)
	if _, err := config.Parse([]byte(y), "x"); err != nil {
		t.Fatalf("written config does not re-parse: %v", err)
	}
}

// INV-A-05：config.Duration 文本往返（YAML / JSON）对所有 time.Duration 取值成立（抽样 + 边界）。
func TestInvariant_DurationRoundTrip(t *testing.T) {
	vals := []int64{0, 1, -1, 999, 1e9, -1e9, 1<<63 - 1, -1 << 63, 36 * 3600 * 1e9, 1500 * 1e6}
	for i := int64(1); i < 1<<40; i *= 7 {
		vals = append(vals, i, -i)
	}
	for _, v := range vals {
		d := config.Duration(v)
		jb, _ := json.Marshal(d)
		var back config.Duration
		if err := json.Unmarshal(jb, &back); err != nil || back != d {
			t.Fatalf("JSON round trip %d -> %s -> %d (%v)", v, jb, back, err)
		}
		y, _ := config.MarshalRaw(&config.Config{Admin: config.Admin{SessionTTL: d}})
		c, err := config.Parse(y, "x")
		if c == nil {
			t.Fatalf("YAML round trip %d: %v\n%s", v, err, y)
		}
		if got := c.RawCopy().Admin.SessionTTL; got != d {
			t.Fatalf("YAML round trip %d -> %d\n%s", v, got, y)
		}
	}

}

// INV-A-08：配置写入合法性与乐观并发——非法 section / 过期 base_hash 一律拒绝，磁盘 YAML 与 hash 保持不变。
func TestInvariant_InvalidOrStaleConfigWriteRejected(t *testing.T) {
	srv, tok := invLiveServer(t, invRichYAML)
	_, g := invDo(t, srv, tok, http.MethodGet, "/admin/api/config/yaml", nil)
	var y0 string
	_ = json.Unmarshal(g["yaml"], &y0)
	_, c0 := invDo(t, srv, tok, http.MethodGet, "/admin/api/config", nil)
	var h0 string
	_ = json.Unmarshal(c0["hash"], &h0)
	bad := []map[string]json.RawMessage{
		{"providers": json.RawMessage(`[{"name":"p","base_url":"not a url"}]`)},
		{"providers": json.RawMessage(`[{"name":"p","base_url":"http://a/v1"},{"name":"p","base_url":"http://b/v1"}]`)},
		{"providers": json.RawMessage(`"oops"`)},
		{"routing": json.RawMessage(`{"routing_groups":{"g":{"type":"usage","members":["nope/x"]}},"default_group":"g"}`)},
		{"general": json.RawMessage(`{"max_body_mb":-5}`)},
		{"updater": json.RawMessage(`{"enabled":true,"source":"github"}`)},
		{"nosuch": json.RawMessage(`{}`)},
	}
	for i, sec := range bad {
		code, _ := invDo(t, srv, tok, http.MethodPut, "/admin/api/config/sections", map[string]any{"base_hash": h0, "sections": sec})
		if code == 200 {
			t.Errorf("bad section %d accepted", i)
		}
	}
	// 过期 hash
	code, _ := invDo(t, srv, tok, http.MethodPut, "/admin/api/config/sections", map[string]any{"base_hash": "deadbeef", "sections": map[string]json.RawMessage{"aliases": json.RawMessage(`[]`)}})
	if code != http.StatusConflict {
		t.Errorf("stale base_hash -> %d, want 409", code)
	}
	_, g = invDo(t, srv, tok, http.MethodGet, "/admin/api/config/yaml", nil)
	var y1 string
	_ = json.Unmarshal(g["yaml"], &y1)
	_, c1 := invDo(t, srv, tok, http.MethodGet, "/admin/api/config", nil)
	var h1 string
	_ = json.Unmarshal(c1["hash"], &h1)
	if y0 != y1 || h0 != h1 {
		t.Fatalf("rejected writes changed on-disk config")
	}
}

// INV-A-09：首次 setup 一次性——并发提交正确 setup code 时恰好一个成功；账号存在后 setup 永远 409。
func TestInvariant_SetupExactlyOnce(t *testing.T) {
	for run := 0; run < 5; run++ {
		db, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		srv := New(Deps{DB: db})
		code := srv.SetupCode()
		const n = 8
		res := make(chan int, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			go func(i int) {
				<-start
				body := `{"code":"` + code + `","username":"u` + strconv.Itoa(i) + `","password":"password-123"}`
				req := httptest.NewRequest(http.MethodPost, "/admin/api/setup", strings.NewReader(body))
				req.Header.Set("X-Gatehouse-Admin", "1")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				res <- rec.Code
			}(i)
		}
		close(start)
		ok := 0
		for i := 0; i < n; i++ {
			c := <-res
			if c == http.StatusOK {
				ok++
			} else if c != http.StatusConflict {
				t.Errorf("unexpected setup status %d", c)
			}
		}
		if ok != 1 {
			t.Fatalf("run %d: %d concurrent setups succeeded, want exactly 1", run, ok)
		}
		if srv.SetupCode() != "" {
			t.Fatal("setup code still available after account creation")
		}
		db.Close()
	}
}
