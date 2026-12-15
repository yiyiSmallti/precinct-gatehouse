package subscription

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription/zcodetest"
)

// zcodeFlowFor opens a flow through ZCodeStart against the stand-in, asking
// fast, so the tests exercise the real start and poll together.
func zcodeFlowFor(t *testing.T, srv *httptest.Server, login string) *ZCodeFlow {
	t.Helper()
	f, err := ZCodeStart(context.Background(), srv.Client(), login)
	if err != nil {
		t.Fatalf("start %s: %v", login, err)
	}
	f.interval = time.Millisecond
	f.deadline = time.Now().Add(5 * time.Second)
	return f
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
		f, err := ZCodeStart(ctx, srv.Client(), login.ID)
		if err != nil {
			t.Fatalf("%s: %v", login.ID, err)
		}
		if f.URL == "" || f.interval != 2*time.Second {
			t.Fatalf("%s: URL %q interval %v", login.ID, f.URL, f.interval)
		}
		// The browser URL is ZCode's own authorize URL as the flow gave
		// it: its callback is ZCode's CLI callback, not the desktop app's
		// sign-in page (whose only redirect is the zcode:// deep link and
		// would open the person's own ZCode app).
		if f.URL != "https://auth.z.ai/authorize?client=zcode" {
			t.Fatalf("%s: the browser URL was rewritten: %s", login.ID, f.URL)
		}
		au, err := url.Parse(f.URL)
		if err != nil {
			t.Fatalf("%s: %v", login.ID, err)
		}
		if strings.Contains(au.String(), "zcode://") || strings.Contains(au.String(), "/app/oauth/login") {
			t.Fatalf("%s: the browser URL opens the desktop app: %s", login.ID, f.URL)
		}
	}
	if _, err := ZCodeStart(ctx, srv.Client(), "zai"); err == nil {
		t.Fatal("the international sign-in is not offered")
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
		if r.URL.Path == "/api/v1/oauth/cli/init" {
			w.Write([]byte(`{"code":200,"data":{"flow_id":"flow1","authorize_url":"https://zcode.z.ai/authorize","poll_interval_sec":1,"expires_at":` + strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10) + `}}`))
			return
		}
		w.Write([]byte(`{"code":1005,"msg":"exceed quota limit"}`))
	}))
	defer srv2.Close()
	pointStandInAt(t, srv2)
	f2 := zcodeFlowFor(t, srv2, "bigmodel")
	if _, err := f2.planOf(context.Background(), "id.sec"); err == nil || !strings.Contains(err.Error(), "1005") {
		t.Fatalf("refused envelope: %v", err)
	}
}

// 3.18's own user_info writes ids as numbers: the sign-in still finishes, and
// the account is named by them (user_id first, as the field order says).
func TestZCodePollNumericIDs(t *testing.T) {
	z := &zcodetest.Server{
		Polls: []map[string]any{
			zcodetest.Ready("sess-1", map[string]any{"access_token": "tok-bm"}, map[string]any{"id": 123456, "user_id": 42, "username": "someone"}),
		},
		Info:   map[string]any{"organizations": []any{zcodetest.Org("org1", "默认机构", zcodetest.Project("p1", "默认项目", 1))}},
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
	if auth.Key != "id1.sec1" || auth.Email != "42" {
		t.Fatalf("auth: %+v", auth)
	}
}

// A 2xx reply this client cannot read ends the sign-in at once: retrying
// would only wait out the deadline.
func TestZCodePollShapeStops(t *testing.T) {
	z := &zcodetest.Server{Polls: []map[string]any{
		zcodetest.Ready("sess-1", map[string]any{"access_token": 123}, nil),
	}}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	start := time.Now()
	_, err := zcodeFlowFor(t, srv, "zai_cn").Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "应答格式不认识") {
		t.Fatalf("err: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the shape error waited %v", time.Since(start))
	}
}

// The poll presents the same Bearer the init made: ZCode returns it as
// poll_token, which is the token the init sent (without the Bearer prefix).
func TestZCodePollCarriesInitBearer(t *testing.T) {
	z := &zcodetest.Server{}
	srv := z.Start(t)
	pointStandInAt(t, srv)
	f := zcodeFlowFor(t, srv, "zai_cn")
	f.deadline = time.Now().Add(40 * time.Millisecond)
	if _, err := f.Poll(context.Background()); err == nil {
		t.Fatal("an unauthorized flow must not finish")
	}
	if len(z.Auths) < 2 {
		t.Fatalf("asked %d cli calls, want init and poll", len(z.Auths))
	}
	if z.Auths[0] == "" || z.Auths[1] != z.Auths[0] {
		t.Fatalf("poll Bearer %q differs from init's %q", z.Auths[1], z.Auths[0])
	}
}
