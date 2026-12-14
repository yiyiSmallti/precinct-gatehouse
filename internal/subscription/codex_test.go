package subscription

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// codexJWT is an unsigned access token whose claims name its account; the
// sign-in reads it, as the Codex CLI does.
func codexJWT(account string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, _ := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": account,
			"chatgpt_plan_type":  "pro",
		},
	})
	return head + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestCodexStartURL(t *testing.T) {
	login, raw, err := Vault{}.Start(Callback, Account{Kind: CodexKind})
	if err != nil || login.State == "" || login.verifier == "" || !login.codex {
		t.Fatalf("start: %v %+v", err, login)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "auth.openai.com" || u.Path != "/oauth/authorize" {
		t.Fatalf("the page: %s", u)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id":                  codexClient,
		"redirect_uri":               Callback,
		"scope":                      codexScope,
		"response_type":              "code",
		"state":                      login.State,
		"code_challenge_method":      "S256",
		"id_token_add_organizations": "true",
		"codex_cli_simplified_flow":  "true",
	} {
		if got := q.Get(k); got != want {
			t.Fatalf("%s = %q, want %q", k, got, want)
		}
	}
	if q.Get("code_challenge") == "" || strings.Contains(q.Get("code_challenge"), login.verifier) {
		t.Fatalf("the challenge should be the S256 of the verifier: %q", q.Get("code_challenge"))
	}
	for _, k := range []string{"ext_agent_host_id", "resource", "nonce"} {
		if q.Get(k) != "" {
			t.Fatalf("%s is not part of the Codex sign-in: %q", k, q.Get(k))
		}
	}
}

func TestCodexFinish(t *testing.T) {
	codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") == "authorization_code" && r.PostForm.Get("code") != "code-1" {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": codexJWT("acct-1"), "refresh_token": "ref-1", "expires_in": 3600,
		})
	}))
	defer codex.Close()
	old := issuer
	issuer = codex.URL
	t.Cleanup(func() { issuer = old })

	login, _, err := Vault{}.Start(Callback, Account{Kind: CodexKind})
	if err != nil {
		t.Fatal(err)
	}
	a := Account{}
	if err := login.Finish(context.Background(), url.Values{"state": {login.State}, "code": {"code-1"}}, &a); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if a.Kind != CodexKind || a.Subject != "acct-1" || a.Access == "" || a.Refresh != "ref-1" || a.ClientID != codexClient {
		t.Fatalf("account: %+v", a)
	}
	if time.Until(a.Expiry) < time.Hour-time.Minute {
		t.Fatalf("expiry: %v", a.Expiry)
	}
	// A canceled callback, a stale state and another account are refused.
	for _, tc := range []struct {
		q url.Values
		a *Account
	}{
		{url.Values{"state": {login.State}, "error": {"access_denied"}}, &Account{}},
		{url.Values{"state": {"wrong"}, "code": {"code-1"}}, &Account{}},
		{url.Values{"state": {login.State}}, &Account{}},
		{url.Values{"state": {login.State}, "code": {"code-1"}}, &Account{Subject: "acct-2"}},
	} {
		if err := login.Finish(context.Background(), tc.q, tc.a); err == nil {
			t.Fatalf("callback %v should be refused", tc.q)
		}
	}
	// Renewal keeps the account and replaces the tokens.
	b := Account{Kind: CodexKind, Subject: "acct-1", Refresh: "ref-1", Expiry: time.Now()}
	if _, err := b.exchange(context.Background(), url.Values{"grant_type": {"refresh_token"}, "refresh_token": {b.Refresh}}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if b.Refresh != "ref-1" || b.Subject != "acct-1" || b.Access == "" {
		t.Fatalf("renewed: %+v", b)
	}
	// The direct-token flow is still what the org binding signs in with.
	if login, _, err := (Vault{}).Start("https://gateway.example/auth/callback", Account{Kind: "chatgpt"}); err != nil || login.codex {
		t.Fatalf("the direct flow: %v %+v", err, login)
	}
}

func TestCodexModelsAndBase(t *testing.T) {
	if got := Base(CodexKind); got != "https://chatgpt.com/backend-api/codex" {
		t.Fatalf("the plan's upstream: %q", got)
	}
	if !IsPlanBase(Base(CodexKind)) || !IsPlanBase(Base("chatgpt")) || IsPlanBase("https://api.anthropic.com") {
		t.Fatal("plan bases")
	}
	models, err := Account{Kind: CodexKind}.AvailableModels(context.Background())
	if err != nil || len(models) == 0 || models[0] != "gpt-6.1-sol" {
		t.Fatalf("models: %v (%v)", models, err)
	}
	for _, m := range models {
		if !strings.HasPrefix(m, "gpt-") {
			t.Fatalf("model %q is not a GPT id", m)
		}
	}
}
