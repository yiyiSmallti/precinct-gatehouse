package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"pgregory.net/rapid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	sdk "github.com/yiyiSmallti/precinct-gatehouse/plugin"
)

// Property tests for provider plugins (P11 and A03 in
// docs/property-tests.md). The test binary doubles as the plugin: started
// with GATEHOUSE_PROP_PLUGIN=provider it serves propProvider over the real
// go-plugin handshake, so the host starts, supervises and restarts a real
// child process.

const propPluginEnv = "GATEHOUSE_PROP_PLUGIN"

func TestMain(m *testing.M) {
	if os.Getenv(propPluginEnv) == "provider" {
		sdk.Serve(sdk.Set{Provider: propProvider{}})
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// propProvider acts on directives in the last user message:
//
//	#stall          never answers (until the call is cancelled)
//	#slow:<ms>      answers after ms milliseconds
//	#err:<text>     fails with a gRPC error whose message echoes text
//	#miderr:<text>  starts a stream, then fails echoing text
//	#crash          exits the process
//
// and otherwise answers 200 with a JSON echo.
type propProvider struct{}

func (propProvider) Chat(ctx context.Context, r *sdk.ChatRequest, send func(*sdk.ChatResponse) error) error {
	var body struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(r.Body, &body)
	msg := ""
	if n := len(body.Messages); n > 0 {
		msg = body.Messages[n-1].Content
	}
	switch {
	case msg == "#crash":
		os.Exit(3)
	case msg == "#stall":
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Second):
		}
	case strings.HasPrefix(msg, "#slow:"):
		ms, _ := strconv.Atoi(strings.TrimPrefix(msg, "#slow:"))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}
	case strings.HasPrefix(msg, "#err:"):
		return status.Error(codes.Internal, "upstream refused: "+strings.TrimPrefix(msg, "#err:"))
	case strings.HasPrefix(msg, "#miderr:"):
		if err := send(&sdk.ChatResponse{Status: 200, ContentType: "text/event-stream", Data: []byte("data: {}\n\n")}); err != nil {
			return err
		}
		return status.Error(codes.Internal, "stream broke: "+strings.TrimPrefix(msg, "#miderr:"))
	}
	b, _ := json.Marshal(map[string]any{"object": "chat.completion", "echo": msg})
	return send(&sdk.ChatResponse{Status: 200, ContentType: "application/json", Data: b})
}

func startPropPlugin(t interface {
	Setenv(string, string)
	Fatalf(string, ...any)
}) (*Host, *Started) {
	t.Setenv(propPluginEnv, "provider")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	h := &Host{}
	cfg := &config.Config{Plugins: []config.Plugin{{Name: "propprov", Kind: sdk.KindProvider, Path: exe, Args: []string{"-test.run=^$"}}}}
	ps, _ := h.StartKind(cfg, sdk.KindProvider, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(ps) != 1 {
		h.Close()
		t.Fatalf("started %d plugins", len(ps))
	}
	if _, ok := ps[0].Impl(); !ok {
		h.Close()
		t.Fatalf("plugin did not start: %+v", ps[0].Status())
	}
	return h, ps[0]
}

func chatBody(msg string) []byte {
	b, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": msg}}})
	return b
}

// TestProp_ProviderPluginHonorsItsTimeoutAndHidesItsErrorText: a call to a
// provider plugin ends by the provider's timeout even when the plugin never
// answers, as a retryable timeout so the gateway fails over (8d0e94c: the
// timeout was not applied and a stalled plugin held the request); a plugin
// that answers in time is relayed; and the text of a plugin error, which may
// echo the prompt, never reaches the error the gateway reports, neither for
// a failed call nor for a stream that breaks after it began (8d0e94c).
func TestProp_ProviderPluginHonorsItsTimeoutAndHidesItsErrorText(t *testing.T) {
	h, s := startPropPlugin(t)
	defer h.Close()
	rapid.Check(t, func(rt *rapid.T) {
		timeout := rapid.SampledFrom([]time.Duration{100 * time.Millisecond, 300 * time.Millisecond, 2 * time.Second}).Draw(rt, "timeout")
		secret := "SECRET-" + rapid.StringMatching(`[a-z0-9]{4,10}`).Draw(rt, "secret")
		kind := rapid.SampledFrom([]string{"ok", "stall", "fast", "late", "err", "miderr"}).Draw(rt, "behaviour")
		msg := map[string]string{
			"ok": "hello " + secret, "stall": "#stall",
			"fast": "#slow:" + strconv.Itoa(int(timeout/time.Millisecond)/5),
			"late": "#slow:" + strconv.Itoa(int(timeout/time.Millisecond)*3),
			"err":  "#err:" + secret, "miderr": "#miderr:" + secret,
		}[kind]
		chat := ProviderChat(s, timeout)
		start := time.Now()
		resp, err := chat(context.Background(), chatBody(msg))
		elapsed := time.Since(start)
		ctx := fmt.Sprintf("%s with timeout %s after %s", kind, timeout, elapsed.Round(time.Millisecond))
		switch kind {
		case "ok", "fast", "miderr":
			if err != nil {
				rt.Fatalf("%s: %v", ctx, err)
			}
			b, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if kind == "miderr" {
				if rerr == nil {
					rt.Fatalf("%s: broken stream read cleanly: %q", ctx, b)
				}
				if strings.Contains(rerr.Error(), secret) {
					rt.Fatalf("%s: stream error carries the plugin's text: %v", ctx, rerr)
				}
				return
			}
			if rerr != nil || resp.StatusCode != 200 {
				rt.Fatalf("%s: %d %q %v", ctx, resp.StatusCode, b, rerr)
			}
		case "stall", "late":
			if err == nil {
				resp.Body.Close()
				rt.Fatalf("%s: answered", ctx)
			}
			var ue *provider.UpstreamError
			if !errors.As(err, &ue) || !ue.Retryable || !strings.Contains(err.Error(), "timeout") {
				rt.Fatalf("%s: error %#v (%v), want a retryable timeout", ctx, err, err)
			}
			if elapsed > timeout+time.Second {
				rt.Fatalf("%s: the call outlived its timeout", ctx)
			}
		case "err":
			if err == nil {
				resp.Body.Close()
				rt.Fatalf("%s: answered", ctx)
			}
			if strings.Contains(err.Error(), secret) {
				rt.Fatalf("%s: error carries the plugin's text: %v", ctx, err)
			}
		}
	})
}

// TestProp_ProviderPluginComesBackAfterACrash: whenever the plugin process
// dies, calls fail fast as retryable "not running" errors (never hang) while
// it is down, the supervisor starts it again within the restart backoff, and
// calls then succeed; each crash counts one restart (ac5d276: a crashed
// plugin stayed down until the gateway restarted).
func TestProp_ProviderPluginComesBackAfterACrash(t *testing.T) {
	h, s := startPropPlugin(t)
	defer h.Close()
	chat := ProviderChat(s, 5*time.Second)
	crashes := 0
	rapid.Check(t, func(rt *rapid.T) {
		// keep the backoff at its minimum: at most two crashes per process
		// lifetime of the test, so the doubling stays within a few seconds
		crash := crashes < 2 && rapid.IntRange(0, 4).Draw(rt, "crash") == 0
		if crash {
			crashes++
			_, err := chat(context.Background(), chatBody("#crash"))
			if err == nil {
				rt.Fatalf("crash call answered")
			}
			down := time.Now()
			// calls while it is down fail fast and retryably
			for time.Since(down) < 200*time.Millisecond {
				start := time.Now()
				resp, err := chat(context.Background(), chatBody("ping"))
				if err == nil {
					resp.Body.Close()
					break // already back
				}
				var ue *provider.UpstreamError
				if !errors.As(err, &ue) || !ue.Retryable || time.Since(start) > time.Second {
					rt.Fatalf("call while down: %v after %s", err, time.Since(start))
				}
				time.Sleep(20 * time.Millisecond)
			}
			deadline := time.Now().Add(RestartBackoffMin*time.Duration(1<<crashes) + 15*time.Second)
			for {
				if st := s.Status(); st.State == StateRunning && st.Restarts == crashes {
					break
				}
				if time.Now().After(deadline) {
					rt.Fatalf("plugin not back after crash %d: %+v", crashes, s.Status())
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		msg := "hello " + rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "msg")
		resp, err := chat(context.Background(), chatBody(msg))
		if err != nil {
			rt.Fatalf("call after %d crashes: %v (%+v)", crashes, err, s.Status())
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(b), msg) {
			rt.Fatalf("answer %q lacks %q", b, msg)
		}
		if st := s.Status(); st.Restarts != crashes {
			rt.Fatalf("%d restarts after %d crashes", st.Restarts, crashes)
		}
	})
}
