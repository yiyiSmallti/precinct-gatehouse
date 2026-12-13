package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/policy"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	sdk "github.com/yiyiSmallti/precinct-gatehouse/plugin"
)

const deviceHeader = "X-Alcove-Device-Channel"

type deviceScope struct{ tenant, user, workspace, channel, model string }
type deviceCall struct {
	body   []byte
	owner  string
	result chan []byte
}
type deviceQueue struct {
	mu     sync.Mutex
	calls  map[string]*deviceCall
	scopes map[string]deviceScope
}

func canUseDevice(pc *policy.Context, class string) bool {
	return pc != nil && pc.ByoAPI && pc.User != "" && pc.Tenant != "" && (pc.ByoMaxClass == "public" || pc.ByoMaxClass == "internal") && pc.WorkspaceID != "" && pc.InstanceID != "" &&
		(class == "public" || class == "internal" && pc.ByoMaxClass == "internal") &&
		(pc.DataClass == "public" || pc.DataClass == "internal" && pc.ByoMaxClass == "internal")
}
func scopeFor(pc *policy.Context, channel, model string) deviceScope {
	return deviceScope{pc.Tenant, pc.User, pc.WorkspaceID, channel, model}
}

// The device holds a fresh random preimage. Only its digest may reach a
// sandbox. No provider address or credential is sent in either direction.
func (p *Pipeline) Device(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tok := Bearer(r)
	if p.Policy == nil || !strings.HasPrefix(tok, "gwt_") {
		w.WriteHeader(401)
		return
	}
	pc, err := p.Policy.Resolve(r.Context(), tok, &sdk.RequestMeta{Source: "alcove"})
	if err != nil || pc == nil || !canUseDevice(pc, pc.DataClass) {
		w.WriteHeader(403)
		return
	}
	p.devices.exchange(w, r, pc)
}

func (q *deviceQueue) exchange(w http.ResponseWriter, r *http.Request, pc *policy.Context) {
	var in struct {
		Proof, Model, ID string
		Result           json.RawMessage
		Probe            bool
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&in) != nil || len(in.Proof) != 64 || in.Model == "" || len(in.Model) > 192 {
		w.WriteHeader(400)
		return
	}
	digest := sha256.Sum256([]byte(in.Proof))
	scope := scopeFor(pc, hex.EncodeToString(digest[:]), in.Model)
	if in.Probe {
		w.WriteHeader(204)
		return
	}

	if in.ID != "" {
		q.mu.Lock()
		defer q.mu.Unlock()
		c := q.calls[in.ID]
		if c == nil || q.scopes[in.ID] != scope || c.owner != pc.InstanceID {
			w.WriteHeader(404)
			return
		}
		select {
		case c.result <- in.Result:
			delete(q.calls, in.ID)
			delete(q.scopes, in.ID)
			w.WriteHeader(204)
		default:
			w.WriteHeader(409)
		}
		return
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		q.mu.Lock()
		for id, c := range q.calls {
			if c.owner == "" && q.scopes[id] == scope {
				c.owner = pc.InstanceID
				q.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"id": id, "body": json.RawMessage(c.body)})
				return
			}
		}
		q.mu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			w.WriteHeader(204)
			return
		case <-tick.C:
		}
	}
}
func (q *deviceQueue) call(ctx context.Context, id string, s deviceScope, body []byte) (*http.Response, error) {
	c := &deviceCall{body: body, result: make(chan []byte, 1)}
	q.mu.Lock()
	if q.calls == nil {
		q.calls = map[string]*deviceCall{}
		q.scopes = map[string]deviceScope{}
	}
	if len(q.calls) >= 128 || q.calls[id] != nil {
		q.mu.Unlock()
		return nil, errors.New("device queue busy")
	}
	q.calls[id] = c
	q.scopes[id] = s
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		if q.calls[id] == c {
			delete(q.calls, id)
			delete(q.scopes, id)
		}
		q.mu.Unlock()
	}()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			q.mu.Lock()
			claimed := c.owner != ""
			q.mu.Unlock()
			if !claimed {
				return nil, errors.New("selected Alcove device is offline")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(4 * time.Minute):
				return nil, errors.New("device response timeout")
			case result := <-c.result:
				return deviceResponse(result)
			}
		case result := <-c.result:
			return deviceResponse(result)
		}
	}
}
func deviceResponse(result []byte) (*http.Response, error) {
	var reply struct{ Choices []json.RawMessage }
	if json.Unmarshal(result, &reply) != nil || len(reply.Choices) == 0 {
		return nil, &provider.UpstreamError{Err: errors.New("device model did not return a completion")}
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(result))}, nil
}
