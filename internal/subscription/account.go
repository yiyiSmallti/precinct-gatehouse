// Package subscription isolates personal plan credentials from generic upstream keys.
package subscription

import (
	"context"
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
const issuer = "https://auth.openai.com"
const resource = "https://api.openai.com/v1"
const direct = "chatgpt.tokens.use.direct"
const dynamic = "dynamic_agent_client"

var client = &http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var keys = oidc.NewRemoteKeySet(context.WithValue(context.Background(), oauth2.HTTPClient, client), issuer+"/.well-known/jwks.json")
var lock sync.Mutex

func Base(kind string) string {
	switch kind {
	case "chatgpt":
		return resource

	}
	return ""
}

type Account struct {
	Kind, Owner, Subject, ClientID, Access, Refresh string
	Expiry                                          time.Time
}

func (a Account) Save(id string) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return keyring.Set(service, "account-"+id, string(b))
}
func Forget(id string) error {
	lock.Lock()
	defer lock.Unlock()
	return keyring.Delete(service, "account-"+id)
}
func Load(id string) (Account, error) {
	var a Account
	raw, err := keyring.Get(service, "account-"+id)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &a)
	}
	return a, err
}
func Access(ctx context.Context, id, owner, base string) (string, error) {
	lock.Lock()
	defer lock.Unlock()
	a, err := Load(id)
	if err != nil || owner == "" || a.Owner != owner || base == "" || Base(a.Kind) != base || a.Access == "" {
		return "", errors.New("订阅账户不可用或归属不符")
	}
	if a.Kind == "chatgpt" && time.Until(a.Expiry) < 90*time.Second {
		if a.Refresh == "" {
			return "", errors.New("请重新登录 ChatGPT")
		}
		_, err = a.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.Refresh}})
		if err != nil {
			return "", err
		}
		if err = a.Save(id); err != nil {
			return "", err
		}
	}
	return a.Access, nil
}

type Login struct{ State, nonce, verifier, redirect string }

func Start(redirect string, a Account) (Login, string, error) {
	lock.Lock()
	defer lock.Unlock()
	host, err := keyring.Get(service, "host")
	if errors.Is(err, keyring.ErrNotFound) {
		host = uuid.New().URN()
		err = keyring.Set(service, "host", host)
	}
	if err != nil {
		return Login{}, "", errors.New("系统钥匙串不可用")
	}
	l := Login{uuid.NewString(), uuid.NewString(), oauth2.GenerateVerifier(), redirect}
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
func (l Login) Finish(ctx context.Context, q url.Values, a *Account) error {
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
