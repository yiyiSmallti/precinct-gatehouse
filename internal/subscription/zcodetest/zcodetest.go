// Package zcodetest is a stand-in for ZCode's sign-in flow (zcode.z.ai) and
// for BigModel's business API, for tests of the login client
// (credentials/zcode.go) and of the settings that drive it. It answers what
// the real endpoints say, the {code, msg, data} envelope and the flow's
// fields among them, with its own code.
package zcodetest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Server is the stand-in's answers for one sign-in test. One server stands
// for both hosts, dispatched on the path. An answer left nil says what
// should not be asked.
type Server struct {
	Init     map[string]any   // the cli/init reply's data
	Polls    []map[string]any // the cli/poll replies' data, one per ask
	Info     map[string]any   // getCustomerInfo's data
	Keys     any              // the keys list's data (a slice of keys)
	Made     map[string]any   // a made key's data
	Secret   string           // a copy's secretKey
	CopyCode int              // a copy's HTTP status when refused, 0 copies
	Subs     any              // the subscription list's data
	Team     map[string]any   // querySubscribeDetail's data
	Asks     []string         // the paths asked, in order
	Auths    []string         // the Authorization header of each cli call, in order
}

// Start starts the stand-in; t.Cleanup closes it.
func (z *Server) Start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z.Asks = append(z.Asks, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		say := func(data any) {
			w.Write([]byte(`{"code":200,"msg":"","data":`))
			json.NewEncoder(w).Encode(data)
			w.Write([]byte(`}`))
		}
		switch {
		case r.URL.Path == "/api/v1/oauth/cli/init":
			z.Auths = append(z.Auths, r.Header.Get("Authorization"))
			if z.Init == nil {
				// The flow the client can open and poll, as ZCode gives it.
				say(map[string]any{
					"flow_id": "flow1", "poll_token": "pt1",
					"authorize_url":     "https://zcode.z.ai/authorize?state=flow1",
					"poll_interval_sec": 1,
					"expires_at":        time.Now().Add(5 * time.Minute).Unix(),
				})
				return
			}
			say(z.Init)
		case strings.HasPrefix(r.URL.Path, "/api/v1/oauth/cli/poll/"):
			z.Auths = append(z.Auths, r.Header.Get("Authorization"))
			if len(z.Polls) == 0 {
				say(map[string]any{"status": "pending"})
				return
			}
			say(z.Polls[0])
			z.Polls = z.Polls[1:]
		case r.URL.Path == "/api/biz/customer/getCustomerInfo":
			if z.Info == nil {
				http.Error(w, `{"code":500,"msg":"no info"}`, 500)
				return
			}
			say(z.Info)
		case strings.HasPrefix(r.URL.Path, "/api/biz/v1/organization/") && strings.Contains(r.URL.Path, "/api_keys/copy/"):
			if z.CopyCode != 0 {
				w.WriteHeader(z.CopyCode)
				w.Write([]byte(`{"code":-1,"msg":"请求地址不允许访问"}`))
				return
			}
			say(map[string]any{"secretKey": z.Secret})
		case strings.HasPrefix(r.URL.Path, "/api/biz/v1/organization/") && strings.HasSuffix(r.URL.Path, "/api_keys"):
			if r.Method == http.MethodPost {
				if z.Made == nil {
					http.Error(w, `{"code":500,"msg":"no make"}`, 500)
					return
				}
				say(z.Made)
				return
			}
			if z.Keys == nil {
				say([]any{})
				return
			}
			say(z.Keys)
		case r.URL.Path == "/api/biz/team/subscribe/product/querySubscribeDetail":
			if z.Team == nil {
				http.Error(w, `{"code":500,"msg":"no team"}`, 500)
				return
			}
			say(z.Team)
		case r.URL.Path == "/api/biz/subscription/list":
			if z.Subs == nil {
				say([]any{})
				return
			}
			say(z.Subs)
		default:
			http.Error(w, `{"code":404,"msg":"接口不存在"}`, 404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Ready is a poll reply's ready answer, for the tests to compose.
func Ready(token string, bigmodel map[string]any, user map[string]any) map[string]any {
	return map[string]any{"status": "ready", "token": token, "bigmodel": bigmodel, "user": user}
}

// Org is one organization of getCustomerInfo's answer, for the tests.
func Org(id, name string, projects ...map[string]any) map[string]any {
	return map[string]any{"organizationId": id, "organizationName": name, "projects": projects}
}

// Project is one project of an organization, for the tests.
func Project(id, name string, projectType any) map[string]any {
	return map[string]any{"projectId": id, "projectName": name, "projectType": projectType}
}

// Key is one entry of a keys list, for the tests.
func Key(name, apiKey string, keyType ...any) map[string]any {
	k := map[string]any{"name": name, "apiKey": apiKey}
	if len(keyType) > 0 {
		k["keyType"] = keyType[0]
	}
	return k
}

// Valid is one subscription of the list, for the tests.
func Valid(productName string) map[string]any {
	return map[string]any{"status": "VALID", "productName": productName}
}
