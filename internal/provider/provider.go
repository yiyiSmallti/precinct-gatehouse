// Package provider sends Chat Completions requests to OpenAI-compatible
// upstreams (DeepSeek, other compatible endpoints, local vLLM/Ollama) and
// tracks their health for failover.
package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/keystore"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription"
)

// Cooldown is how long a failed model is skipped by order groups.
const Cooldown = 30 * time.Second

type ctxKey int

const compressHdrCtxKey ctxKey = 1

// WithSession scopes OpenCode Go routing to the authenticated caller and
// conversation. The upstream never receives a raw tenant or conversation ID.
func WithSession(ctx context.Context, caller, session string) context.Context {
	if session == "" {
		return ctx
	}
	digest := sha256.Sum256([]byte(caller + "\x00" + session))
	return context.WithValue(ctx, sessionKey{}, fmt.Sprintf("%x", digest[:]))
}

type sessionKey struct{}

type compressHeaders struct {
	noCompress      string
	contextCompress string
}

// WithCompressHeaders annotates ctx with client context-compression control headers
// so Provider.Chat forwards them upstream.
func WithCompressHeaders(ctx context.Context, noCompress, contextCompress string) context.Context {
	if noCompress == "" && contextCompress == "" {
		return ctx
	}
	return context.WithValue(ctx, compressHdrCtxKey, compressHeaders{
		noCompress:      noCompress,
		contextCompress: contextCompress,
	})
}

func compressHeadersFromContext(ctx context.Context) (string, string) {
	v, _ := ctx.Value(compressHdrCtxKey).(compressHeaders)
	return v.noCompress, v.contextCompress
}

// Registry holds every configured provider.
type Registry struct {
	byName map[string]*Provider
	health sync.Map // model ref -> time.Time (unhealthy until)
}

// Provider is one upstream.
type Provider struct {
	Owner, Subscription, ReviewLogin string
	vault                            subscription.Vault
	Name                             string
	BaseURL                          string
	Target                           string
	Models                           []string
	Pricing                          map[string]config.Pricing
	SystemPrompt                     string
	ExtraBody                        map[string]any
	SSEKeepaliveSec                  int
	key                              string
	client                           *http.Client
	plug                             func(ctx context.Context, body []byte) (*http.Response, error)
}

// SetPlugin routes a provider's calls to a provider plugin.
func (r *Registry) SetPlugin(name string, fn func(ctx context.Context, body []byte) (*http.Response, error)) {
	if p := r.byName[name]; p != nil {
		p.plug = fn
	}
}

// NewRegistry resolves keys and builds HTTP clients.
// If resolve is nil, keystore.Resolve is used.
func NewRegistry(cfg *config.Config, resolve func(ref string) (string, error)) (*Registry, error) {
	if resolve == nil {
		resolve = keystore.Resolve
	}
	r := &Registry{byName: map[string]*Provider{}}
	for _, pc := range cfg.Providers {
		key, err := resolve(pc.KeyRef)
		if err != nil {
			return nil, fmt.Errorf("provider %s: %w", pc.Name, err)
		}
		baseURL := pc.BaseURL
		if baseURL == "" && pc.Tiered != nil {
			baseURL = "http://tiered.invalid/v1"
		}
		sseKeepaliveSec := 0
		if pc.Tiered != nil {
			sseKeepaliveSec = pc.Tiered.SSEKeepaliveSec
		}
		r.byName[pc.Name] = &Provider{
			ReviewLogin: pc.ReviewLogin, Owner: pc.Owner, Subscription: pc.Subscription, Name: pc.Name, BaseURL: baseURL, Target: pc.Target, Models: pc.Models, Pricing: pc.Pricing,
			SystemPrompt: pc.SystemPrompt, ExtraBody: pc.ExtraBody, SSEKeepaliveSec: sseKeepaliveSec, key: key,
			client: &http.Client{
				Transport: upstreamTransport,
				Timeout:   pc.Timeout.D(300 * time.Second),
				// never follow redirects: a redirect could replay the request
				// body to a host outside the provider's trust boundary
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			},
		}
	}
	return r, nil
}

// upstreamTransport is http.DefaultTransport with a larger idle pool. The
// default keeps 2 idle connections per host, so with more than 2 requests in
// flight to one provider the extras were closed after each response and the
// next request paid a new TCP and TLS handshake. It is shared by every
// registry so a config reload keeps the warm connections.
var upstreamTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 512
	t.MaxIdleConnsPerHost = 64
	return t
}()

// SetTransport overrides the underlying HTTP RoundTripper for a named provider.
func (r *Registry) SetTransport(name string, rt http.RoundTripper) {
	if p := r.byName[name]; p != nil && rt != nil {
		p.client.Transport = rt
	}
}

// Lookup splits "<provider>/<model>" and returns the provider and model id.
func (r *Registry) Lookup(ref string) (*Provider, string, bool) {
	name, model, ok := strings.Cut(ref, "/")
	if !ok {
		return nil, "", false
	}
	p := r.byName[name]
	return p, model, p != nil
}

// Healthy reports whether a model is outside its failure cooldown.
func (r *Registry) Healthy(ref string) bool {
	v, ok := r.health.Load(ref)
	return !ok || time.Now().After(v.(time.Time))
}

// MarkFailed starts the cooldown for a model.
func (r *Registry) MarkFailed(ref string) { r.health.Store(ref, time.Now().Add(Cooldown)) }

// MarkOK clears the cooldown.
func (r *Registry) MarkOK(ref string) { r.health.Delete(ref) }

// Cost prices a call.
func (p *Provider) Cost(model string, prompt, completion int) float64 {
	pr, ok := p.Pricing[model]
	if !ok {
		return 0
	}
	return (float64(prompt)*pr.Input + float64(completion)*pr.Output) / 1e6
}

// UpstreamError is a failed upstream call. Retryable errors trigger failover.
type UpstreamError struct {
	Status    int
	Body      []byte
	Header    http.Header
	Err       error
	Retryable bool
}

func (e *UpstreamError) Error() string {
	// The body is never included: providers may echo prompt text, and this
	// message ends up in audit records and client error messages.
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("upstream status %d", e.Status)
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// Chat posts body to <base_url>/chat/completions. On success the caller owns
// resp.Body. Any non-2xx is returned as *UpstreamError with the body read.
func (p *Provider) Chat(ctx context.Context, body []byte) (*http.Response, error) {
	auth := subscription.Auth{Token: p.key}
	gpt := false
	if p.Subscription != "" {
		if p.Owner == "" || ctx.Value(callerKey{}) != p.Owner || p.Target != "external" || p.plug != nil {
			return nil, &UpstreamError{Status: 403}
		}
		var err error
		auth, err = p.vault.Access(ctx, p.Subscription, p.Owner, p.BaseURL, p.ReviewLogin)
		if err != nil {
			return nil, &UpstreamError{Status: 403, Err: err}
		}
		gpt = subscription.IsPlanBase(p.BaseURL)
	}
	if p.plug != nil {
		return p.plug(ctx, body)
	}
	return p.sendChat(ctx, body, auth, gpt)
}

func (p *Provider) sendChat(ctx context.Context, body []byte, auth subscription.Auth, gpt bool) (*http.Response, error) {
	endpoint := p.BaseURL + "/chat/completions"
	if p.Subscription != "" {
		var data map[string]json.RawMessage
		var model string
		if json.Unmarshal(body, &data) != nil || json.Unmarshal(data["model"], &model) != nil || !slices.Contains(p.Models, model) {
			return nil, &UpstreamError{Status: 403}
		}
	}
	if gpt {
		var err error
		endpoint = p.BaseURL + "/responses"
		body, err = responsesRequest(body)
		if err != nil {
			return nil, &UpstreamError{Status: 400, Err: err}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &UpstreamError{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.EqualFold(req.URL.Hostname(), "opencode.ai") || p.Name == "opencode-go" {
		if id, _ := ctx.Value(sessionKey{}).(string); id != "" {
			req.Header.Set("X-Opencode-Session", id)
		}
	}
	if auth.Token != "" {
		req.Header.Set("Authorization", "Bearer "+auth.Token)
	}
	if gpt && auth.AccountID != "" {
		// chatgpt.com's Codex backend, as the Codex CLI calls it.
		session := uuid.NewString()
		req.Header.Set("chatgpt-account-id", auth.AccountID)
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("originator", "gatehouse")
		req.Header.Set("session-id", session)
		req.Header.Set("x-client-request-id", session)
	}
	if noComp, compCtrl := compressHeadersFromContext(ctx); noComp != "" || compCtrl != "" {
		if noComp != "" {
			req.Header.Set("X-No-Compress", noComp)
		}
		if compCtrl != "" {
			req.Header.Set("X-Context-Compress", compCtrl)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, &UpstreamError{Err: err, Retryable: ctx.Err() == nil}
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &UpstreamError{Status: resp.StatusCode, Body: b, Header: resp.Header.Clone(), Retryable: resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408}
	}
	if gpt {
		return responsesReply(resp)
	}
	return resp, nil
}

// ProbePlanZCode validates a ZCode sign-in's GLM Coding Plan key before the
// channel is saved.
func ProbePlanZCode(ctx context.Context, key, model string) error {
	p := Provider{BaseURL: subscription.ZCodeBase, client: &http.Client{Timeout: 45 * time.Second, Transport: upstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	payload, _ := json.Marshal(wireMap{"model": model, "messages": []any{wireMap{"role": "user", "content": "Reply only OK."}}, "max_tokens": 16})
	r, err := p.sendChat(ctx, payload, subscription.Auth{Token: key}, false)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var result struct {
		Choices []struct{ Message *struct{ Content string } }
	}
	if json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&result) != nil || len(result.Choices) == 0 || result.Choices[0].Message == nil || result.Choices[0].Message.Content == "" {
		return errors.New("模型没有返回有效文本")
	}
	return nil
}

// Device sends the buffered, already masked completion through the active device.
func Device(call func(context.Context, []byte) (*http.Response, error)) *Provider {
	return &Provider{Name: "alcove-device", Target: "byo_api", plug: call}
}

// ProbePlan validates the selected model before persisting a new account.
func ProbePlan(ctx context.Context, a subscription.Account, model string) error {
	p := Provider{BaseURL: subscription.Base(a.Kind), client: &http.Client{Timeout: 45 * time.Second, Transport: upstreamTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	payload, _ := json.Marshal(wireMap{"model": model, "messages": []any{wireMap{"role": "user", "content": "Reply only OK."}}, "max_tokens": 16})
	r, err := p.sendChat(ctx, payload, subscription.Auth{Token: a.Access, AccountID: a.Subject}, subscription.IsPlanBase(subscription.Base(a.Kind)))
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var result struct {
		Choices []struct{ Message *struct{ Content string } }
	}
	if json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&result) != nil || len(result.Choices) == 0 || result.Choices[0].Message == nil || result.Choices[0].Message.Content == "" {
		return errors.New("模型没有返回有效文本")
	}
	return nil
}

func (r *Registry) SetSubscriptionStorage(v subscription.Vault) {
	for _, pr := range r.byName {
		if pr.Subscription != "" {
			pr.vault = v
		}
	}
}
