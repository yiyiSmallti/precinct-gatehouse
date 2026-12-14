package subscription

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription/zcodetest"
)

// zcodeFlowFor is a flow whose hosts are the stand-in's, asking fast.
func zcodeFlowFor(t *testing.T, srv *httptest.Server, login string) *ZCodeFlow {
	t.Helper()
	l, ok := ZCodeLoginOf(login)
	if !ok {
		t.Fatalf("no login %q", login)
	}
	return &ZCodeFlow{
		login: l, flowID: "flow1", pollAuth: "Bearer test", device: "dev1", version: "4.2.0",
		client: srv.Client(), site: srv.URL,
		URL: srv.URL + "/authorize", interval: time.Millisecond, deadline: time.Now().Add(5 * time.Second),
	}
}

// pointStandInAt points ZCode's and BigModel's roots at srv for the test.
func pointStandInAt(t *testing.T, srv *httptest.Server) {
	t.Helper()
	site, root, sub := zcodeSite, bigmodelRoot, bigmodelSubRoot
	t.Cleanup(func() { zcodeSite, bigmodelRoot, bigmodelSubRoot = site, root, sub })
	zcodeSite, bigmodelRoot, bigmodelSubRoot = srv.URL, srv.URL, srv.URL
}

func TestZCodeStartBuildsBrowserURL(t *testing.T) {
	srv := (&zcodetest.Server{Init: map[string]any{
		"flow_id": "flow1", "authorize_url": "https://auth.z.ai/authorize?client=zcode", "poll_interval_sec": 2, "expires_at": time.Now().Add(5 * time.Minute).Unix(),
	}}).Start(t)
	pointStandInAt(t, srv)
	ctx := context.Background()
	for _, login := range ZCodeLogins {
		f, err := ZCodeStart(ctx, srv.Client(), login.ID, "")
		if err != nil {
			t.Fatalf("%s: %v", login.ID, err)
		}
		if f.URL == "" || f.interval != 2*time.Second {
			t.Fatalf("%s: URL %q interval %v", login.ID, f.URL, f.interval)
		}
		// The back parameter: BigModel's page names it redirect, the China
		// sign-in's redirect_uri. The back itself names ZCode's callback.
		param := "redirect_uri"
		if login.ID == "bigmodel" {
			param = "redirect"
		}
		au, err := url.Parse(f.URL)
		if err != nil {
			t.Fatalf("%s: %v", login.ID, err)
		}
		back, err := url.Parse(au.Query().Get(param))
		if err != nil || back.Path != "/app/oauth/login" {
			t.Fatalf("%s: the page's back parameter is wrong: %s", login.ID, f.URL)
		}
		if got := back.Query().Get("redirect"); got != "zcode://oauth/callback" {
			t.Fatalf("%s: the back's redirect is %q", login.ID, got)
		}
		if back.Query().Get("app_version") == "" {
			t.Fatalf("%s: the back names no app_version", login.ID)
		}
		if login.ID == "zai_cn" && back.Query().Get("provider") != "zai_cn" {
			t.Fatalf("zai_cn: the back does not name itself: %s", back)
		}
	}
	if _, err := ZCodeStart(ctx, srv.Client(), "zai", ""); err == nil {
		t.Fatal("the international sign-in is not offered")
	}
	// A gateway signs in through its own landing page, not ZCode's deep link.
	f, err := ZCodeStart(ctx, srv.Client(), "bigmodel", "http://127.0.0.1:18792/zcode/callback")
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(f.URL)
	back, _ := url.Parse(au.Query().Get("redirect"))
	if got := back.Query().Get("redirect"); got != "http://127.0.0.1:18792/zcode/callback" {
		t.Fatalf("the back's redirect is %q", got)
	}
}

func TestZCodePollOwnKey(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			{"status": "pending"},
			zcodetest.Ready("sess-1", map[string]any{"access_token": "tok-bm"}, map[string]any{"email": "a@b.c"}),
		},
		Info: map[string]any{"organizations": []any{
			zcodetest.Org("org2", "别的机构", zcodetest.Project("p9", "项目九", 1)),
			zcodetest.Org("org1", "默认机构", zcodetest.Project("p2", "别的项目", 1), zcodetest.Project("p1", "默认项目", 1)),
		}},
		Keys:   []any{zcodetest.Key(zcodeKeyName, "id1")},
		Secret: "sec1",
		Subs:   []any{zcodetest.Valid("GLM Coding Pro")},
	}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	auth, err := zcodeFlowFor(t, srv, "zai_cn").Poll(context.Background())
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if auth.Key != "id1.sec1" || auth.Email != "a@b.c" || auth.Plan != "GLM Coding Pro" || auth.Team != "" {
		t.Fatalf("auth: %+v", auth)
	}
	// The default organization's default project is asked for the key.
	if !strings.Contains(strings.Join(z.Asks, " "), "organization/org1/projects/p1/api_keys") {
		t.Fatalf("asks: %v", z.Asks)
	}
}

func TestZCodePollKeyMade(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			zcodetest.Ready("", map[string]any{"accessToken": "tok-bm"}, map[string]any{"name": "阿明"}),
		},
		Info: map[string]any{"organizations": []any{
			zcodetest.Org("org1", "默认机构", zcodetest.Project("p1", "默认项目", "1")),
		}},
		Made:   map[string]any{"apiKey": "id9"},
		Secret: "sec9",
		Subs:   []any{zcodetest.Valid("GLM Coding Lite")},
	}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	auth, err := zcodeFlowFor(t, srv, "bigmodel").Poll(context.Background())
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if auth.Key != "id9.sec9" || auth.Email != "阿明" || auth.Plan != "GLM Coding Lite" {
		t.Fatalf("auth: %+v", auth)
	}
}

func TestZCodePollDeclinedAndUnlinked(t *testing.T) {
	srv := (&zcodetest.Server{Polls: []map[string]any{{"status": "failed"}}}).Start(t)
	pointStandInAt(t, srv)
	if _, err := zcodeFlowFor(t, srv, "zai_cn").Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "被取消") {
		t.Fatalf("declined: %v", err)
	}
	// A China sign-in ready without its session token, and one whose
	// account has no BigModel account linked.
	srv = (&zcodetest.Server{Polls: []map[string]any{zcodetest.Ready("", map[string]any{}, nil)}}).Start(t)
	pointStandInAt(t, srv)
	if _, err := zcodeFlowFor(t, srv, "zai_cn").Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "会话") {
		t.Fatalf("no session: %v", err)
	}
	srv = (&zcodetest.Server{Polls: []map[string]any{zcodetest.Ready("sess-1", map[string]any{}, nil)}}).Start(t)
	pointStandInAt(t, srv)
	if _, err := zcodeFlowFor(t, srv, "zai_cn").Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "绑定") {
		t.Fatalf("unlinked: %v", err)
	}
}

func TestZCodePollTeamSeat(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			zcodetest.Ready("", map[string]any{"access_token": "tok-bm"}, map[string]any{"email": "t@b.c"}),
		},
		Info: map[string]any{"organizations": []any{
			zcodetest.Org("org1", "默认机构", zcodetest.Project("p1", "默认项目", 1), zcodetest.Project("pt", "团队项目", 2)),
		}},
		Keys:   []any{zcodetest.Key(zcodeKeyName, "id1"), zcodetest.Key(zcodeTeamName, "tid", 2)},
		Secret: "tsec",
		Team:   map[string]any{"status": "EFFECTIVE", "memberGrantStatus": "VALID", "hasSubscription": true, "productName": "GLM Coding Team"},
		Subs:   []any{}, // the account's own key has no plan
	}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	auth, err := zcodeFlowFor(t, srv, "bigmodel").Poll(context.Background())
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if auth.Key != "tid.tsec" || auth.Plan != "GLM Coding Team" || auth.Team == "" {
		t.Fatalf("auth: %+v", auth)
	}
	if !strings.Contains(strings.Join(z.Asks, " "), "organization/org1/projects/pt/api_keys") {
		t.Fatalf("asks: %v", z.Asks)
	}
}

func TestZCodePollCopyRefused(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			zcodetest.Ready("", map[string]any{"access_token": "tok-bm"}, map[string]any{"email": "c@b.c"}),
		},
		Info: map[string]any{"organizations": []any{
			zcodetest.Org("org1", "默认机构", zcodetest.Project("p1", "默认项目", 1)),
		}},
		Keys:     []any{zcodetest.Key(zcodeKeyName, "id1")},
		CopyCode: http.StatusForbidden,
	}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	_, err := zcodeFlowFor(t, srv, "bigmodel").Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "手动填入") {
		t.Fatalf("copy refused: %v", err)
	}
}

func TestZCodePollNoPlan(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			zcodetest.Ready("", map[string]any{"access_token": "tok-bm"}, map[string]any{"email": "n@b.c"}),
		},
		Info: map[string]any{"organizations": []any{
			zcodetest.Org("org1", "默认机构", zcodetest.Project("p1", "默认项目", 1)),
		}},
		Keys:   []any{zcodetest.Key(zcodeKeyName, "id1")},
		Secret: "sec1",
		Subs:   []any{},
	}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	_, err := zcodeFlowFor(t, srv, "bigmodel").Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "glm-coding") {
		t.Fatalf("no plan: %v", err)
	}
}

func TestZCodeEnvelopeCode(t *testing.T) {
	// A refused ask under an HTTP 200, as BigModel's routes say it.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"code":1005,"msg":"exceed quota limit"}`))
	}))
	defer srv2.Close()
	pointStandInAt(t, srv2)
	f2 := zcodeFlowFor(t, srv2, "bigmodel")
	if _, err := f2.planOf(context.Background(), "id.sec"); err == nil || !strings.Contains(err.Error(), "1005") {
		t.Fatalf("refused envelope: %v", err)
	}
}
