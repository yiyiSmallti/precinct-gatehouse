// Package subscription isolates personal plan credentials from generic upstream keys.
package subscription

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
)

const service = "precinct-gatehouse-subscriptions"

// issuer is OpenAI's sign-in service; a var, for the tests to point at their
// own server.
var issuer = "https://auth.openai.com"

const resource = "https://api.openai.com/v1"
const direct = "chatgpt.tokens.use.direct"
const dynamic = "dynamic_agent_client"

// A personal gateway signs into the ChatGPT plan the way the Codex CLI does,
// which is what pi-ai's openai-codex provider and magpie run: the Codex CLI's
// OAuth client, and requests served by chatgpt.com's Codex backend. The org
// binding keeps the direct-token flow, whose redirect is the console's own.
const (
	// CodexKind is the route id of the ChatGPT plan's personal sign-in.
	CodexKind   = "chatgpt-codex"
	codexClient = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexScope  = "openid profile email offline_access"
	codexClaim  = "https://api.openai.com/auth"
)

// Callback is the Codex client's one allowed redirect: its address on
// 127.0.0.1:1455. A personal sign-in must listen there.
const Callback = "http://localhost:1455/auth/callback"

var client = &http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var keys = oidc.NewRemoteKeySet(context.WithValue(context.Background(), oauth2.HTTPClient, client), issuer+"/.well-known/jwks.json")
var lock sync.Mutex

func Base(kind string) string {
	switch kind {
	case "chatgpt":
		return resource
	case CodexKind:
		return "https://chatgpt.com/backend-api/codex"
	}
	return ""
}

// IsPlanBase reports whether base is a subscription plan's upstream, either
// the Codex backend or the direct-token API.
func IsPlanBase(base string) bool {
	return base != "" && (base == Base(CodexKind) || base == Base("chatgpt"))
}

// CodexModels are the models the Codex backend serves a ChatGPT plan, as
// pi-ai's openai-codex catalog lists them.
func CodexModels() []string {
	return []string{"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.6-terra", "gpt-6-sol", "gpt-6-astra"}
}

// Auth is what a provider sends upstream for a subscription: the access
// token and, for the Codex plan, the account its requests go to.
type Auth struct{ Token, AccountID string }

type Account struct {
	Review                                          string
	Kind, Owner, Subject, ClientID, Access, Refresh string
	Expiry                                          time.Time
}

func (v Vault) Save(id string, a Account) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return v.write("account-"+id, string(b))
}
func (v Vault) Load(id string) (Account, error) {
	var a Account
	raw, err := v.read("account-" + id)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &a)
	}
	return a, err
}
func (v Vault) Access(ctx context.Context, id, owner, base, review string) (Auth, error) {
	lock.Lock()
	defer lock.Unlock()
	a, err := v.Load(id)
	if err != nil || owner == "" || a.Owner != owner || a.Review != review || base == "" || Base(a.Kind) != base || a.Access == "" {
		return Auth{}, errors.New("订阅账户不可用或归属不符")
	}
	if (a.Kind == "chatgpt" || a.Kind == CodexKind) && time.Until(a.Expiry) < 90*time.Second {
		if a.Refresh == "" {
			return Auth{}, errors.New("请重新登录 ChatGPT")
		}
		_, err = a.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.Refresh}})
		if err != nil {
			return Auth{}, err
		}
		if err = v.Save(id, a); err != nil {
			return Auth{}, err
		}
	}
	if a.Kind == CodexKind {
		return Auth{Token: a.Access, AccountID: a.Subject}, nil
	}
	return Auth{Token: a.Access}, nil
}

type Login struct {
	State, nonce, verifier, redirect string
	codex                            bool
}

func (v Vault) Start(redirect string, a Account) (Login, string, error) {
	if a.Kind == CodexKind || redirect == Callback {
		l := Login{State: uuid.NewString(), verifier: oauth2.GenerateVerifier(), redirect: redirect, codex: true}
		q := url.Values{
			"response_type": {"code"}, "client_id": {codexClient}, "redirect_uri": {redirect},
			"scope": {codexScope}, "state": {l.State},
			"code_challenge":             {oauth2.S256ChallengeFromVerifier(l.verifier)},
			"code_challenge_method":      {"S256"},
			"id_token_add_organizations": {"true"},
			"codex_cli_simplified_flow":  {"true"},
			"originator":                 {"gatehouse"},
		}
		return l, issuer + "/oauth/authorize?" + q.Encode(), nil
	}
	lock.Lock()
	defer lock.Unlock()
	host, err := v.read("host")
	if errors.Is(err, keyring.ErrNotFound) {
		host = uuid.New().URN()
		err = v.write("host", host)
	}
	if err != nil {
		return Login{}, "", errors.New("订阅凭据存储不可用")
	}
	l := Login{State: uuid.NewString(), nonce: uuid.NewString(), verifier: oauth2.GenerateVerifier(), redirect: redirect}
	q := url.Values{"ext_agent_host_id": {host}, "response_type": {"code"}, "redirect_uri": {redirect}, "resource": {resource}, "scope": {"openid profile email offline_access resource.invoke " + direct}, "state": {l.State}, "nonce": {l.nonce}, "code_challenge": {oauth2.S256ChallengeFromVerifier(l.verifier)}, "code_challenge_method": {"S256"}}
	if a.ClientID == "" {
		q.Set("client_id", dynamic)
		q.Set("agent_name_hint", "Gatehouse")
	} else {
		q.Set("client_id", a.ClientID)
	}
	return l, issuer + "/api/accounts/authorize?" + q.Encode(), nil
}
func (a *Account) exchange(ctx context.Context, q url.Values) (string, error) {
	if a.Kind == CodexKind {
		return a.exchangeCodex(ctx, q)
	}
	q.Set("client_id", a.ClientID)
	q.Set("resource", resource)
	req, err := http.NewRequestWithContext(ctx, "POST", issuer+"/api/accounts/oauth/token", strings.NewReader(q.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r, err := client.Do(req)
	if err != nil {
		return "", errors.New("无法连接 OpenAI 授权服务")
	}
	defer r.Body.Close()
	var t struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		ID      string `json:"id_token"`
		Scope   string
		Seconds int `json:"expires_in"`
	}
	if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&t) != nil || t.Access == "" || t.Seconds <= 0 {
		return "", fmt.Errorf("OpenAI 授权或续期失败 (%d)，请重新登录", r.StatusCode)
	}
	if a.Access == "" || t.Scope != "" {
		scopes := strings.Fields(t.Scope)
		if !slices.Contains(scopes, direct) || !slices.Contains(scopes, "resource.invoke") {
			return "", errors.New("未获得 ChatGPT 套餐推理权限")
		}
	}
	a.Access = t.Access
	a.Expiry = time.Now().Add(time.Duration(t.Seconds) * time.Second)
	if t.Refresh != "" {
		a.Refresh = t.Refresh
	}
	return t.ID, nil
}

// exchangeCodex trades a code or refresh token for the Codex plan's tokens
// and reads the account they are for, as the Codex CLI does.
func (a *Account) exchangeCodex(ctx context.Context, q url.Values) (string, error) {
	q.Set("client_id", codexClient)
	req, err := http.NewRequestWithContext(ctx, "POST", issuer+"/oauth/token", strings.NewReader(q.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	r, err := client.Do(req)
	if err != nil {
		return "", errors.New("无法连接 OpenAI 授权服务")
	}
	defer r.Body.Close()
	var t struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		ID      string `json:"id_token"`
		Seconds int    `json:"expires_in"`
	}
	if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&t) != nil || t.Access == "" || t.Seconds <= 0 {
		return "", fmt.Errorf("OpenAI 授权或续期失败 (%d)，请重新登录", r.StatusCode)
	}
	account, err := codexAccount(t.Access)
	if err != nil {
		return "", err
	}
	if a.Subject != "" && a.Subject != account {
		return "", errors.New("ChatGPT 账户与该渠道绑定的账户不符")
	}
	a.Subject = account
	a.ClientID = codexClient
	a.Access = t.Access
	a.Expiry = time.Now().Add(time.Duration(t.Seconds) * time.Second)
	if t.Refresh != "" {
		a.Refresh = t.Refresh
	}
	return t.ID, nil
}

// codexAccount reads the account id from an access token's claims: the
// sign-in trusts the token's transport, not a local signature check.
func codexAccount(access string) (string, error) {
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		return "", errors.New("ChatGPT 授权的 token 看不懂")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", errors.New("ChatGPT 授权的 token 看不懂")
	}
	var claims struct {
		Auth struct {
			Account string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Auth.Account == "" {
		return "", errors.New("ChatGPT 授权的 token 里没有账号 ID")
	}
	return claims.Auth.Account, nil
}

func (l Login) Finish(ctx context.Context, q url.Values, a *Account) error {
	if l.codex {
		if q.Get("state") != l.State || q.Get("error") != "" || q.Get("code") == "" {
			return errors.New("登录已取消或回调无效")
		}
		a.Kind = CodexKind
		a.Access = ""
		a.Refresh = ""
		_, err := a.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {l.verifier}, "redirect_uri": {l.redirect}})
		return err
	}
	id := q.Get("client_id")
	if id == "" {
		id = a.ClientID
	}
	if q.Get("state") != l.State || q.Get("error") != "" || q.Get("code") == "" || id == "" || id == dynamic || a.ClientID != "" && id != a.ClientID {
		return errors.New("登录已取消或回调无效")
	}
	a.ClientID = id
	a.Access = ""
	a.Refresh = ""
	raw, err := a.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "code_verifier": {l.verifier}, "redirect_uri": {l.redirect}})
	if err != nil {
		return err
	}
	token, err := oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: id}).Verify(ctx, raw)
	if err != nil || token.Nonce != l.nonce || token.Subject == "" || a.Subject != "" && a.Subject != token.Subject {
		return errors.New("ChatGPT 账户身份校验失败")
	}
	a.Subject = token.Subject
	return nil
}
func (a Account) AvailableModels(ctx context.Context) ([]string, error) {
	if a.Kind == CodexKind {
		return CodexModels(), nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", Base(a.Kind)+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Access)
	r, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接厂商模型服务")
	}
	defer r.Body.Close()
	var list struct {
		Data   []struct{ ID string }
		Models []struct{ Slug, Visibility string }
	}
	if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&list) != nil {
		return nil, fmt.Errorf("无法获取模型列表 (%d)", r.StatusCode)
	}
	var models []string
	if a.Kind == "chatgpt" {
		for _, m := range list.Models {
			if (m.Visibility == "" || m.Visibility == "list") && strings.HasPrefix(m.Slug, "gpt-") {
				models = append(models, m.Slug)
			}
		}
	}
	prefix := "gpt-"
	for _, m := range list.Data {
		if strings.HasPrefix(strings.ToLower(m.ID), prefix) && !strings.ContainsAny(m.ID, " /\r\n") && !slices.Contains(models, m.ID) {
			models = append(models, m.ID)
		}
	}
	if len(models) == 0 {
		return nil, errors.New("账户没有可用模型")
	}
	return models, nil
}
