package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenCodeSession(t *testing.T) {
	sessions := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions <- r.Header.Get("X-Opencode-Session")
		w.WriteHeader(200)
	}))
	defer srv.Close()
	request := func(prov, caller, sid string) string {
		p := Provider{Name: prov, BaseURL: srv.URL, client: srv.Client()}
		resp, err := p.Chat(WithSession(context.Background(), caller, sid), []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return <-sessions
	}
	id := request("opencode-go", "a", "private-id")
	if len(id) != 64 || strings.Contains(id, "private-id") || id != request("opencode-go", "a", "private-id") || id == request("opencode-go", "b", "private-id") || id == request("opencode-go", "a", "next") {
		t.Fatal("session isolation")
	}
	if request("other", "a", "private-id") != "" || request("opencode-go", "a", "") != "" {
		t.Fatal("unexpected header")
	}
}
