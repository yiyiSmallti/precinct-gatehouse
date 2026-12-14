package subscription

// ZCode's GLM Coding Plan, signed in through zcode.z.ai, as magpie's
// opencode-zcode-auth does it: a flow ZCode opens (cli/init) and is polled
// for (cli/poll). With the account's sign-in it finds or makes the coding
// plan key (zcode-api-key, usageScene 1) in the account's default project
// and reads its secret <id>.<secret>; that key serves the same plans the
// zai-coding-cn route's key does, at BigModel's endpoints.
//
// Only the sign-ins that reach a BigModel account are offered: zai_cn
// (ZCode 3.18's China sign-in, zchat.z.ai, whose plans are the linked
// BigModel account's; zai-org/ZCode docs/zcode-login-rework.md) and
// bigmodel (BigModel's own, the one ZCode 3.17 had for China). The Z.ai
// international sign-in (chat.z.ai) is left out: its key serves api.z.ai,
// and zai-coding-cn, BigModel's, is the only GLM Coding route the runtime
// takes a key for.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ZCodeLogin is one way into ZCode's sign-in flow, each reaching a
// BigModel account, whose GLM Coding Plan the zai-coding-cn route serves.
type ZCodeLogin struct {
	ID   string // the provider ZCode's cli/init takes
	Name string // what the settings page calls it
	Host string // the site the browser signs in to
}

// ZCodeLogins are the sign-ins, the domestic one first, as ZCode's own
// picker lists them.
var ZCodeLogins = []ZCodeLogin{
	{ID: "zai_cn", Name: "Z.ai 中国（国内）", Host: "zchat.z.ai"},
	{ID: "bigmodel", Name: "智谱 BigModel", Host: "bigmodel.cn"},
}

// ZCodeLoginOf returns the login named id.
func ZCodeLoginOf(id string) (ZCodeLogin, bool) {
	for _, l := range ZCodeLogins {
		if l.ID == id {
			return l, true
		}
	}
	return ZCodeLogin{}, false
}

// zcodeSite is ZCode's own address, which opens the sign-in flow and is
// polled for it. A var, for the tests to point at their own server.
var zcodeSite = "https://zcode.z.ai"

// bigmodelRoot is BigModel's business API, where the sign-in's calls go;
// bigmodelSubRoot sits beside the plan's endpoint, at open.bigmodel.cn.
// Vars, for the tests to point at their own servers.
var (
	bigmodelRoot    = "https://bigmodel.cn"
	bigmodelSubRoot = "https://open.bigmodel.cn"
)

const (
	zcodeKeyName  = "zcode-api-key"      // the account's own coding plan key
	zcodeTeamName = "zcode-team-api-key" // a team seat's key
	// codingPlanScene is the usageScene a coding plan key is made with
	// (API_KEY_USAGE_SCENE.CODING_PLAN in zai-org/ZCode; 2 is pay as you go).
	codingPlanScene = 1
	// zcodeFallbackVersion is the newest client ZCode serves when this was
	// written. ZCode gates by the version and answers an older one with
	// empty 200 envelopes, so a machine with no ZCode (or an old one) asks
	// as this.
	zcodeFallbackVersion = "4.2.0"
)

// ZCodeFlow is a sign-in flow ZCode opened: the page to open in the
// browser, and the poll that finishes it.
type ZCodeFlow struct {
	// URL is the sign-in page in the browser; the sign-in finishes on its
	// own once the browser has signed in.
	URL      string
	login    ZCodeLogin
	flowID   string
	pollAuth string // the Bearer the init made, which the poll carries
	device   string // X-Device-Mid, as ZCode tells zcode.z.ai
	version  string // the ZCode client asked as
	interval time.Duration
	deadline time.Time
	client   *http.Client
	site     string // zcode.z.ai, for tests
}

// ZCodeBase is where a ZCode sign-in's GLM Coding Plan key serves the models:
// BigModel's coding endpoint, which both sign-ins reach.
const ZCodeBase = "https://open.bigmodel.cn/api/coding/paas/v4"

// ZCodeAuth is what a finished sign-in gives: the coding plan key, the
// account's email and the plan's name.
type ZCodeAuth struct {
	Key   string // <id>.<secret>
	Email string
	Plan  string
	Team  string // a team seat's plan, "" for the account's own
}

// ZCodeStart opens ZCode's sign-in flow for login: it POSTs cli/init with
// a Bearer of its own and returns the browser URL to open. Poll waits for
// the browser to finish it.
func ZCodeStart(ctx context.Context, client *http.Client, login string) (*ZCodeFlow, error) {
	l, ok := ZCodeLoginOf(login)
	if !ok {
		return nil, fmt.Errorf("unknown ZCode sign-in %q", login)
	}
	if client == nil {
		client = http.DefaultClient
	}
	poll := make([]byte, 32)
	if _, err := rand.Read(poll); err != nil {
		return nil, err
	}
	f := &ZCodeFlow{
		login:    l,
		pollAuth: "Bearer " + hex.EncodeToString(poll),
		device:   zcodeUUID(),
		version:  zcodeVersion(),
		client:   client,
		site:     zcodeSite,
	}
	var d struct {
		FlowID          string `json:"flow_id"`
		AuthorizeURL    string `json:"authorize_url"`
		PollIntervalSec int    `json:"poll_interval_sec"`
		ExpiresAt       int64  `json:"expires_at"`
	}
	if err := f.call(ctx, http.MethodPost, f.site+"/api/v1/oauth/cli/init", f.pollAuth, map[string]any{"provider": l.ID}, &d, nil); err != nil {
		return nil, fmt.Errorf("ZCode 登录：%w", err)
	}
	u, err := url.Parse(d.AuthorizeURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("ZCode 没有给出登录页")
	}
	// Where Z.ai sends the browser back, as ZCode sets it: BigModel's page
	// names it redirect, the others redirect_uri, and the China sign-in's
	// back names itself, so the page sends its code to zai_cn's callback.
	// ZCode's page allows this one redirect; the sign-in itself finishes by
	// polling, and the console reports it there.
	q := url.Values{"redirect": {"zcode://oauth/callback"}, "app_version": {f.version}}
	if l.ID == "zai_cn" {
		q.Set("provider", l.ID)
	}
	param := "redirect_uri"
	if l.ID == "bigmodel" {
		param = "redirect"
	}
	qu := u.Query()
	qu.Set(param, f.site+"/app/oauth/login?"+q.Encode())
	u.RawQuery = qu.Encode()
	f.URL = u.String()
	f.flowID = d.FlowID
	f.interval = time.Duration(max(d.PollIntervalSec, 1)) * time.Second
	if d.ExpiresAt > 0 {
		f.deadline = time.UnixMilli(d.ExpiresAt * 1000)
	} else {
		f.deadline = time.Now().Add(5 * time.Minute)
	}
	return f, nil
}

// Poll waits for the browser to finish the sign-in, then reads what it
// gives: the account's coding plan key in its default project, or a team
// seat's; the account's email; the plan's name. ctx cancels the wait.
func (f *ZCodeFlow) Poll(ctx context.Context) (*ZCodeAuth, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.interval):
		}
		if time.Now().After(f.deadline) {
			return nil, errors.New("登录超时了，再试一次")
		}
		var d struct {
			Status string `json:"status"`
			// Token is ZCode's own session, which its Start Plan is spent
			// with; the runtime takes a key, so here it is a sanity check
			// alone (the China sign-in answers ready without it when the
			// page was not finished).
			Token    string    `json:"token"`
			Bigmodel zcodeToks `json:"bigmodel"`
			User     zcodeUser `json:"user"`
		}
		err := f.call(ctx, http.MethodGet, f.site+"/api/v1/oauth/cli/poll/"+url.PathEscape(f.flowID), f.pollAuth, nil, &d, nil)
		if err != nil {
			var e *ZCodeError
			if errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != http.StatusRequestTimeout && e.Status != http.StatusTooManyRequests {
				return nil, fmt.Errorf("ZCode 登录：%w", err)
			}
			if errors.Is(err, errZCodeShape) {
				// The service answered in a shape this client cannot read;
				// asking again would only wait out the deadline.
				return nil, fmt.Errorf("ZCode 登录：应答格式不认识（%v），升级后再试", err)
			}
			continue // a hiccup: ask again
		}
		switch d.Status {
		case "pending", "":
			continue
		case "failed":
			return nil, fmt.Errorf("在 %s 的登录被取消了", f.login.Name)
		case "ready":
			// The China sign-in's plans are its linked BigModel account's,
			// whose token comes beside ZCode's own session (none when the
			// account has none linked).
			token := d.Bigmodel.first()
			if f.login.ID == "zai_cn" && strings.TrimSpace(d.Token) == "" {
				return nil, fmt.Errorf("%s 的应答里没有会话，请再登录一次", f.login.Name)
			}
			if token == "" {
				if f.login.ID == "zai_cn" {
					return nil, fmt.Errorf("这个 %s 账号还没有绑定智谱 BigModel 账号，先在 ZCode 里用手机号绑定，再登录一次", f.login.Name)
				}
				return nil, fmt.Errorf("%s 的应答里没有 OAuth token，请再登录一次", f.login.Name)
			}
			return f.signedIn(ctx, token, d.User)
		default:
			return nil, fmt.Errorf("ZCode 登录：没认出的应答 %s", d.Status)
		}
	}
}

// zcodeToks is an OAuth token as the poll names it, in one of two spellings.
type zcodeToks struct {
	AccessToken  string `json:"access_token"`
	AccessToken2 string `json:"accessToken"`
}

func (t zcodeToks) first() string { return firstStr(t.AccessToken, t.AccessToken2) }

// signedIn reads what the sign-in gives: the account's own coding plan key
// in its default project, or a team seat's; the account's email; the plan's
// name. BigModel's business API takes the sign-in's token bare.
func (f *ZCodeFlow) signedIn(ctx context.Context, token string, user zcodeUser) (*ZCodeAuth, error) {
	info, err := f.customerInfo(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("BigModel 账号：%w", err)
	}
	var copyRefused, noProject bool
	key, err := f.ownKey(ctx, token, info)
	switch {
	case err == nil:
		planName, perr := f.planOf(ctx, key)
		if perr != nil {
			return nil, fmt.Errorf("GLM Coding Plan：%w", perr)
		}
		if planName != "" {
			return &ZCodeAuth{Key: key, Email: user.who(), Plan: planName}, nil
		}
	case zcodeCopyRefused(err):
		copyRefused = true
	case zcodeNoProject(err):
		noProject = true
	default:
		return nil, err
	}
	// No plan of the account's own: a seat on a team's, then.
	tkey, tplan, terr := f.teamKey(ctx, token, info)
	if terr == nil {
		return &ZCodeAuth{Key: tkey, Email: user.who(), Plan: tplan, Team: tplan}, nil
	}
	switch {
	case copyRefused || zcodeCopyRefused(terr):
		return nil, errors.New("智谱没有给出这个 key 的 secret（ZCode 4.0 起改为短期项目 token），请到智谱开放平台控制台复制 key 手动填入")
	case noProject:
		return nil, errors.New("这个账号没有能放 API key 的项目，也没有团队的 GLM Coding Plan")
	case !errors.Is(terr, errZCodeNoSeat):
		return nil, terr // the team's own refusal, in its own words
	}
	return nil, errors.New("这个账号没有 GLM Coding Plan（自己或团队的），请先在 bigmodel.cn/glm-coding 订阅，或手动粘贴一个已有的 key")
}

// errZCodeShape marks a 2xx reply this client cannot read: a protocol
// difference, not a network hiccup.
var errZCodeShape = errors.New("unexpected reply shape")

// zcodeUser is who the poll says signed in.
type zcodeUser struct {
	Email       string  `json:"email"`
	Name        string  `json:"name"`
	UserID      zcodeID `json:"user_id"`
	DisplayName string  `json:"displayName"`
	Username    string  `json:"username"`
	ID          zcodeID `json:"id"`
}

// zcodeID is an identifier the service writes as a string or a number.
type zcodeID string

func (id *zcodeID) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) == 0 || bytes.Equal(b, []byte("null")):
		*id = ""
	case b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*id = zcodeID(s)
	default:
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*id = zcodeID(n.String())
	}
	return nil
}

func (id zcodeID) String() string { return string(id) }

// who names the account: email first, then the names the sites give; 3.18's
// own user_info keeps id/username/displayName alone.
func (u zcodeUser) who() string {
	return firstStr(strings.TrimSuffix(strings.TrimSpace(u.Email), "@phone.local"), u.Name, u.UserID.String(), u.DisplayName, u.Username, u.ID.String(), "ZCode")
}

func firstStr(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// zcodeProject is one project of an organization; 2 is a team's plan.
type zcodeProject struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	ProjectType any    `json:"projectType"`
}

// zcodeInfo is what getCustomerInfo says of an account.
type zcodeInfo struct {
	Organizations []struct {
		OrganizationID   string         `json:"organizationId"`
		OrganizationName string         `json:"organizationName"`
		Projects         []zcodeProject `json:"projects"`
	} `json:"organizations"`
}

func (f *ZCodeFlow) customerInfo(ctx context.Context, token string) (*zcodeInfo, error) {
	var info zcodeInfo
	if err := f.call(ctx, http.MethodGet, bigmodelRoot+"/api/biz/customer/getCustomerInfo", token, nil, &info, nil); err != nil {
		return nil, err
	}
	return &info, nil
}

// zcodeStr is v as the catalog spells it, a project type being a number or
// a string of one.
func zcodeStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

// errZCodeNoProject says the account has no project for an API key;
// errZCodeNoSeat that no team project gives it one.
var (
	errZCodeNoProject = errors.New("this account has no project for an API key")
	errZCodeNoSeat    = errors.New("no team plan gives this account a seat")
)

func zcodeNoProject(err error) bool { return errors.Is(err, errZCodeNoProject) }

// zcodeCopyError is a key whose secret the site won't give, with its id.
type zcodeCopyError struct {
	ID  string
	Err error
}

func (e *zcodeCopyError) Error() string { return e.Err.Error() }
func (e *zcodeCopyError) Unwrap() error { return e.Err }

// zcodeCopyRefused says the site answered a key's copy and gave no secret on
// purpose: refused (403 「请求地址不允许访问」) or a route it no longer has
// (「接口不存在: /v1/organization/…」, an HTTP 404 or a 404 in the envelope).
// ZCode 4.0 never asks the copy — it trades the key's id for a short-lived
// project token, which a stored credential cannot renew.
func zcodeCopyRefused(err error) bool {
	var e *zcodeCopyError
	return errors.As(err, &e)
}

// ownKey is the account's own coding plan key, in its default organization
// ("默认机构", else the first with a non-team project) and its default
// project ("默认项目", else the first), made when it isn't there.
func (f *ZCodeFlow) ownKey(ctx context.Context, token string, info *zcodeInfo) (string, error) {
	org, proj := "", ""
	for _, o := range info.Organizations {
		var ps []zcodeProject
		for _, p := range o.Projects {
			if p.ProjectID == "" || zcodeStr(p.ProjectType) == "2" {
				continue // 2 is a team's plan
			}
			ps = append(ps, p)
		}
		if o.OrganizationID == "" || len(ps) == 0 {
			continue
		}
		def := ps[0].ProjectID
		for _, p := range ps {
			if strings.Contains(p.ProjectName, "默认项目") {
				def = p.ProjectID
				break
			}
		}
		named := strings.Contains(o.OrganizationName, "默认机构")
		if org == "" || named {
			org, proj = o.OrganizationID, def
			if named {
				break
			}
		}
	}
	if org == "" {
		return "", errZCodeNoProject
	}
	return f.projectKey(ctx, token, org, proj, zcodeKeyName, 0, nil)
}

// teamKey is the account's seat on a team's plan: the first team project
// whose plan is in force and gives it a seat, and that project's key.
func (f *ZCodeFlow) teamKey(ctx context.Context, token string, info *zcodeInfo) (string, string, error) {
	why := ""
	for _, o := range info.Organizations {
		for _, p := range o.Projects {
			if o.OrganizationID == "" || p.ProjectID == "" || zcodeStr(p.ProjectType) != "2" {
				continue
			}
			headers := map[string]string{
				"Bigmodel-Organization": o.OrganizationID,
				"Bigmodel-Project":      p.ProjectID,
				"Set-Language":          "zh",
				"Accept-Language":       "en-US,en",
			}
			var d struct {
				Status            string `json:"status"`
				MemberGrantStatus string `json:"memberGrantStatus"`
				HasSubscription   *bool  `json:"hasSubscription"`
				ProductName       string `json:"productName"`
			}
			if err := f.call(ctx, http.MethodGet, bigmodelRoot+"/api/biz/team/subscribe/product/querySubscribeDetail", token, nil, &d, headers); err != nil {
				continue
			}
			status := strings.ToUpper(d.Status)
			grant := strings.ToUpper(d.MemberGrantStatus)
			if (d.HasSubscription != nil && !*d.HasSubscription) || status != "EFFECTIVE" || grant != "VALID" {
				if why == "" && status == "EFFECTIVE" && grant == "UNASSIGNED" {
					why = "这个账号在团队的 GLM Coding Plan 里还没有席位，请团队管理员分配席位后再登录"
				}
				continue
			}
			key, err := f.projectKey(ctx, token, o.OrganizationID, p.ProjectID, zcodeTeamName, 2, headers)
			if err != nil {
				return "", "", err
			}
			return key, firstStr(d.ProductName, "GLM Coding Team"), nil
		}
	}
	if why != "" {
		return "", "", errors.New(why)
	}
	return "", "", errZCodeNoSeat
}

// planOf is the plan a key has, "" for none; a read that failed is an
// error, "" alone being a plan there is none of.
func (f *ZCodeFlow) planOf(ctx context.Context, key string) (string, error) {
	var subs []struct {
		Status      string `json:"status"`
		ProductName string `json:"productName"`
	}
	if err := f.call(ctx, http.MethodGet, bigmodelSubRoot+"/api/biz/subscription/list", key, nil, &subs, nil); err != nil {
		return "", err
	}
	for _, s := range subs {
		if strings.EqualFold(strings.TrimSpace(s.Status), "VALID") {
			return s.ProductName, nil
		}
	}
	return "", nil
}

// projectKey finds the project's key named name (of keyType, 0 for any),
// makes it when it isn't there and reads its secret: <id>.<secret>. A key
// made is made for the coding plan, as ZCode makes it. A secret refused is
// a zcodeCopyError.
func (f *ZCodeFlow) projectKey(ctx context.Context, token, org, project, name string, keyType int, headers map[string]string) (string, error) {
	keys := bigmodelRoot + "/api/biz/v1/organization/" + url.PathEscape(org) + "/projects/" + url.PathEscape(project) + "/api_keys"
	var list []struct {
		Name    string `json:"name"`
		APIKey  string `json:"apiKey"`
		KeyType any    `json:"keyType"`
	}
	if err := f.call(ctx, http.MethodGet, keys, token, nil, &list, headers); err != nil {
		return "", fmt.Errorf("智谱 API keys：%w", err)
	}
	id := ""
	for _, k := range list {
		if k.Name != name || k.APIKey == "" {
			continue
		}
		if keyType != 0 && zcodeStr(k.KeyType) != strconv.Itoa(keyType) {
			continue
		}
		id = k.APIKey
	}
	if id == "" {
		create := map[string]any{"name": name, "usageScene": codingPlanScene}
		if keyType != 0 {
			create["keyType"] = keyType
		}
		var made struct {
			APIKey string `json:"apiKey"`
		}
		if err := f.call(ctx, http.MethodPost, keys, token, create, &made, headers); err != nil {
			return "", fmt.Errorf("智谱 API key：%w", err)
		}
		id = made.APIKey
	}
	if id == "" {
		return "", errors.New("智谱没有给出 API key")
	}
	var copied struct {
		SecretKey string `json:"secretKey"`
	}
	if err := f.call(ctx, http.MethodGet, keys+"/copy/"+url.PathEscape(id), token, nil, &copied, headers); err != nil {
		var e *ZCodeError
		if errors.As(err, &e) && (e.Status == http.StatusForbidden || e.Status == http.StatusNotFound || e.EnvCode == http.StatusForbidden || e.EnvCode == http.StatusNotFound) {
			return "", &zcodeCopyError{ID: id, Err: err}
		}
		return "", fmt.Errorf("智谱 API key：%w", err)
	}
	if copied.SecretKey == "" {
		return "", &zcodeCopyError{ID: id, Err: errors.New("智谱没有给出 API key 的 secret")}
	}
	return id + "." + copied.SecretKey, nil
}

// ZCodeError is what a refused call says, with its HTTP status and the
// envelope's code when the reply carried one.
type ZCodeError struct {
	Status  int
	EnvCode int
	Msg     string
}

func (e *ZCodeError) Error() string {
	switch {
	case e.Msg != "" && e.EnvCode > 0:
		return fmt.Sprintf("%s（%d，code %d）", e.Msg, e.Status, e.EnvCode)
	case e.Msg != "":
		return fmt.Sprintf("%s（%d）", e.Msg, e.Status)
	}
	return fmt.Sprintf("%d %s", e.Status, http.StatusText(e.Status))
}

// call asks one of Z.ai's JSON endpoints, which wrap what they say in
// {code, msg, data}: a code of 0 or 200 is a success. zcode.z.ai is told
// the machine's id (X-Device-Mid), as ZCode tells it.
func (f *ZCodeFlow) call(ctx context.Context, method, rawURL, auth string, body any, out any, headers map[string]string) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ZCode/"+f.version)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if strings.HasPrefix(rawURL, f.site+"/") {
		req.Header.Set("X-Device-Mid", f.device)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	var env struct {
		Code any             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(raw, &env)
	code := zcodeStr(env.Code)
	if res.StatusCode/100 != 2 {
		said := env.Msg
		if said == "" {
			said = errorText(raw)
		}
		e := &ZCodeError{Status: res.StatusCode, Msg: said}
		if n, cerr := strconv.Atoi(code); cerr == nil {
			e.EnvCode = n
		}
		return e
	}
	if code != "" && code != "0" && code != "200" {
		n, _ := strconv.Atoi(code)
		return &ZCodeError{Status: res.StatusCode, EnvCode: n, Msg: env.Msg}
	}
	if out != nil && len(env.Data) > 0 && !bytes.Equal(bytes.TrimSpace(env.Data), []byte("null")) {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("%w: %v", errZCodeShape, err)
		}
	}
	return nil
}

// zcodeUUID is a version 4 shaped UUID, as ZCode's X-Device-Mid carries.
func zcodeUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// zcodeSemver is a version an engine is unpacked under.
var zcodeSemver = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// zcodeVersion is the ZCode client this signs in and asks as: ZCODE_APP_VERSION
// when it names one, else the newest of the engine the installed ZCode
// unpacked and zcodeFallbackVersion.
func zcodeVersion() string {
	if forced := strings.TrimSpace(os.Getenv("ZCODE_APP_VERSION")); zcodeSemver.MatchString(forced) {
		return forced
	}
	if installed := zcodeInstalledVersion(); zcodeSemver.MatchString(installed) && zcodeNewer(installed, zcodeFallbackVersion) {
		return installed
	}
	return zcodeFallbackVersion
}

// zcodeInstalledVersion is the highest engine version the installed ZCode
// unpacked, under whichever platform folder it chose, "" when it has none.
// ZCode 3.14 can move its data (数据存储路径): setting.json's dataBaseDir
// says where, an absolute path alone.
func zcodeInstalledVersion() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	// The engines sit in the data folder's .zcode/v2/runtime/provider, under
	// a platform folder each; setting.json's dataBaseDir moves the folder.
	data := home
	if b, err := os.ReadFile(filepath.Join(home, ".zcode", "v2", "setting.json")); err == nil {
		var s struct {
			DataBaseDir string `json:"dataBaseDir"`
		}
		if json.Unmarshal(b, &s) == nil {
			if t := strings.TrimSpace(s.DataBaseDir); filepath.IsAbs(t) {
				data = t
			}
		}
	}
	root := filepath.Join(data, ".zcode", "v2", "runtime", "provider")
	best := ""
	platforms, _ := os.ReadDir(root)
	for _, p := range platforms {
		if !p.IsDir() {
			continue
		}
		engines, _ := os.ReadDir(filepath.Join(root, p.Name()))
		for _, e := range engines {
			if e.IsDir() && zcodeSemver.MatchString(e.Name()) && (best == "" || zcodeNewer(e.Name(), best)) {
				best = e.Name()
			}
		}
	}
	return best
}

// zcodeNewer says semver a is newer than semver b.
func zcodeNewer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3 && i < len(as) && i < len(bs); i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x > y
		}
	}
	return false
}

// errorText is a failed reply's own words: its error field, else the body
// trimmed to a line.
func errorText(body []byte) string {
	var e struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != nil {
		switch v := e.Error.(type) {
		case string:
			return v
		case map[string]any:
			if m, ok := v["message"].(string); ok {
				return m
			}
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ZCodeModels lists the models a ZCode key serves: the endpoint's own list
// when it answers one, else the plan's catalog.
func ZCodeModels(ctx context.Context, key string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", ZCodeBase+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	c := &http.Client{Timeout: 20 * time.Second}
	var models []string
	if r, err := c.Do(req); err == nil {
		defer r.Body.Close()
		var list struct {
			Data []struct{ ID string }
		}
		if r.StatusCode/100 == 2 && json.NewDecoder(r.Body).Decode(&list) == nil {
			for _, m := range list.Data {
				if strings.HasPrefix(strings.ToLower(m.ID), "glm-") && !strings.ContainsAny(m.ID, " /\r\n") && !slices.Contains(models, m.ID) {
					models = append(models, m.ID)
				}
			}
		}
	}
	if len(models) == 0 {
		models = []string{"glm-5.3", "glm-5.3-flash"}
	}
	return models, nil
}
