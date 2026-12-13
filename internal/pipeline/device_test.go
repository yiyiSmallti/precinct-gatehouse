package pipeline

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/policy"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDeviceScope(t *testing.T) {
	pc := &policy.Context{Tenant: "org", User: "u", WorkspaceID: "ws", InstanceID: "mac", DataClass: "public", ByoAPI: true, ByoMaxClass: "internal"}
	for _, class := range []string{"public", "internal", "confidential", ""} {
		pc.DataClass = class
		if canUseDevice(pc, class) != (class == "public" || class == "internal") || canUseDevice(pc, "confidential") {
			t.Fatal(class)
		}
	}
	pc.DataClass = "internal"
	pc.ByoAPI = false
	if canUseDevice(pc, "internal") {
		t.Fatal("disabled")
	}
	pc.ByoAPI = true
	var q deviceQueue
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	proof := strings.Repeat("a", 64)
	s := scopeFor(pc, fmt.Sprintf("%x", sha256.Sum256([]byte(proof))), "demo")
	done := make(chan error, 1)
	go func() {
		r, e := q.call(ctx, "req", s, []byte(`{"model":"demo"}`))
		if r != nil {
			r.Body.Close()
		}
		done <- e
	}()
	invoke := func(extra string) int {
		r := httptest.NewRequest("POST", "/v1/device", strings.NewReader(`{"model":"demo","proof":"`+proof+`"`+extra+`}`)).WithContext(ctx)
		w := httptest.NewRecorder()
		q.exchange(w, r, pc)
		return w.Code
	}
	if invoke("") != 200 {
		t.Fatal("poll")
	}
	const answer = `,"id":"req","result":{"choices":[{}]}`
	pc.InstanceID = "other"
	if invoke(answer) != 404 {
		t.Fatal("wrong device")
	}
	pc.InstanceID = "mac"
	pc.WorkspaceID = "other"
	if invoke(answer) != 404 {
		t.Fatal("wrong workspace")
	}
	pc.WorkspaceID = "ws"
	if invoke(answer) != 204 || invoke(answer) != 404 {
		t.Fatal("replay")
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
}
