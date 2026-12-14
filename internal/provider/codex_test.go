package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription"
)

// A ChatGPT plan's request goes to the Codex backend as the Codex CLI sends
// it: the Responses body, the account's id, the experimental stream headers,
// and one session for the request's pair of headers. Its SSE answer comes
// back as one chat completion.
func TestCodexPlanRequest(t *testing.T) {
	var got http.Header
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/codex/responses" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		got = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: response.completed\n"+
			`data: {"type":"response.completed","response":{"id":"r1","model":"gpt-6.1-sol","created_at":1,`+
			`"output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}],`+
			`"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`+"\n\n")
	}))
	defer srv.Close()

	p := &Provider{
		Name: "chatgpt", BaseURL: srv.URL + "/codex", Target: "external",
		Subscription: "s1", Models: []string{"gpt-6.1-sol"}, client: srv.Client(),
	}
	payload, _ := json.Marshal(map[string]any{
		"model":    "gpt-6.1-sol",
		"messages": []any{map[string]any{"role": "user", "content": "Reply only OK."}},
	})
	res, err := p.sendChat(context.Background(), payload, subscription.Auth{Token: "tok-1", AccountID: "acct-1"}, true)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	defer res.Body.Close()
	var out struct {
		Object  string
		Choices []struct {
			Message struct{ Role, Content string }
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("reply is not JSON: %v", err)
	}
	if out.Object != "chat.completion" || len(out.Choices) != 1 || out.Choices[0].Message.Content != "OK" {
		t.Fatalf("reply: %+v", out)
	}
	for k, want := range map[string]string{
		"Authorization":      "Bearer tok-1",
		"Chatgpt-Account-Id": "acct-1",
		"Openai-Beta":        "responses=experimental",
		"Originator":         "gatehouse",
		"Accept":             "text/event-stream",
		"Content-Type":       "application/json",
	} {
		if got.Get(k) != want {
			t.Fatalf("%s = %q, want %q", k, got.Get(k), want)
		}
	}
	if got.Get("session-id") == "" || got.Get("session-id") != got.Get("x-client-request-id") {
		t.Fatalf("session headers: %q %q", got.Get("session-id"), got.Get("x-client-request-id"))
	}
	if body["model"] != "gpt-6.1-sol" || body["store"] != false || body["stream"] != true {
		t.Fatalf("body: %v", body)
	}
	if _, ok := body["messages"]; ok {
		t.Fatalf("the chat body should be converted to responses input: %v", body)
	}
	input, _ := body["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("input: %v", body["input"])
	}
	m, _ := input[0].(map[string]any)
	if m["role"] != "user" || m["content"] != "Reply only OK." {
		t.Fatalf("input message: %v", m)
	}
	// The direct-token flow (no account id) keeps the plain plan path.
	if _, err := p.sendChat(context.Background(), payload, subscription.Auth{Token: "tok-1"}, true); err != nil {
		t.Fatalf("direct plan: %v", err)
	} else if got.Get("Chatgpt-Account-Id") != "" {
		t.Fatalf("the direct flow should carry no account header: %q", got.Get("Chatgpt-Account-Id"))
	}
	// A model the plan's channel does not list is refused before any call.
	payload, _ = json.Marshal(map[string]any{"model": "gpt-other", "messages": []any{}})
	if _, err := p.sendChat(context.Background(), payload, subscription.Auth{Token: "tok-1", AccountID: "acct-1"}, true); err == nil {
		t.Fatal("a model outside the channel should be refused")
	} else if ue, ok := err.(*UpstreamError); !ok || ue.Status != 403 {
		t.Fatalf("refusal: %v", err)
	}
}
