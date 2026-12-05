package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	"pgregory.net/rapid"
)

// Property tests for stream relay classification and timing; ids refer to
// docs/property-tests.md.

var propEvents = map[string]string{
	"content":  `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}` + "\n\n",
	"evline":   "event: chunk\n" + `data: {"choices":[{"index":0,"delta":{"content":"y"}}]}` + "\n\n",
	"usage":    `data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}` + "\n\n",
	"comment":  ": ping\n\n",
	"garbage":  "data: not-json\n\n",
	"finish":   `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
	"done":     "data: [DONE]\n\n",
	"error":    `data: {"error":{"message":"boom","type":"server_error"}}` + "\n\n",
	"nullfin":  `data: {"choices":[{"index":0,"delta":{"content":"z"},"finish_reason":null}]}` + "\n\n",
	"crlf":     "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"w\"}}]}\r\n\r\n",
	"usagefin": `data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}` + "\n\n",
}

var propEventNames = []string{"content", "evline", "usage", "comment", "garbage", "finish", "done", "error", "nullfin", "crlf", "usagefin"}

type errAfter struct{ err error }

func (e errAfter) Read([]byte) (int, error) { return 0, e.err }

// lineFacts classifies one SSE line as flushEvent reads it.
func lineFacts(line string, clientUsage bool) (content, done, streamErr, dropEvent bool) {
	data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
	if !ok {
		return
	}
	data = strings.TrimSpace(data)
	if data == "[DONE]" {
		return false, true, false, false
	}
	if data == "" || data[0] != '{' {
		return
	}
	var o map[string]any
	if json.Unmarshal([]byte(data), &o) != nil {
		return
	}
	if e, ok := o["error"]; ok && e != nil {
		return false, true, true, false
	}
	ch, _ := o["choices"].([]any)
	for _, c := range ch {
		if cm, _ := c.(map[string]any); cm != nil && cm["finish_reason"] != nil {
			done = true
		}
	}
	if o["usage"] != nil && len(ch) == 0 && !clientUsage {
		return false, done, false, true
	}
	return true, done, false, false
}

// TestProp_RelayStreamOutcome: for any upstream SSE stream the relay
//   - succeeds only when the stream completed: it ended (EOF) after a
//     [DONE] or a finish_reason and carried no error event (68e55e8: a
//     stream cut before completion was relayed as a success);
//   - reports an error event as 502 upstream_error and every other cut as 502
//     upstream_stream_interrupted (355aa73);
//   - passes every event through except a usage-only chunk the client did not
//     ask for;
//   - sets TTFT on the first content-bearing event only: comments,
//     keepalives, unparseable data, error events and dropped usage chunks do
//     not count (bdefef6).
func TestProp_RelayStreamOutcome(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfN(rapid.SampledFrom(propEventNames), 0, 8).Draw(t, "events")
		clientUsage := rapid.Bool().Draw(t, "clientUsage")
		var delivered strings.Builder
		var wantOut strings.Builder
		var content, done, streamErr bool
		for _, n := range names {
			ev := propEvents[n]
			delivered.WriteString(ev)
			drop := false
			for _, l := range strings.Split(ev, "\n") {
				c, d, e, dr := lineFacts(l, clientUsage)
				content, done, streamErr = content || c, done || d, streamErr || e
				if dr {
					drop = true
					break
				}
			}
			if !drop {
				wantOut.WriteString(ev)
			}
		}
		raw := delivered.String()
		// the connection may be cut anywhere, even inside an event
		if rapid.Bool().Draw(t, "cut") && len(raw) > 0 {
			at := rapid.IntRange(0, len(raw)).Draw(t, "cutAt")
			raw = raw[:at]
			// recompute from what actually arrived, as one partial event at the end
			content, done, streamErr = false, false, false
			wantOut.Reset()
			for _, ev := range splitEvents(raw) {
				drop := false
				for _, l := range strings.Split(ev, "\n") {
					c, d, e, dr := lineFacts(l, clientUsage)
					content, done, streamErr = content || c, done || d, streamErr || e
					if dr {
						drop = true
						break
					}
				}
				if !drop {
					wantOut.WriteString(ev)
				}
			}
		}
		end := rapid.SampledFrom([]string{"eof", "reset"}).Draw(t, "end")
		var body io.Reader = strings.NewReader(raw)
		if end == "reset" {
			body = io.MultiReader(body, errAfter{errors.New("connection reset by peer")})
		}
		rec := httptest.NewRecorder()
		st := &reqState{w: rec, start: time.Now().Add(-time.Hour), bodyDone: time.Now()}
		p := &Pipeline{}
		_, err := p.relayStream(context.Background(), st, &http.Response{Body: io.NopCloser(body)}, clientUsage, 0)

		var oe *oai.Error
		if err != nil && !errors.As(err, &oe) {
			t.Fatalf("non-oai error %v", err)
		}
		switch {
		case end == "reset":
			if oe == nil || oe.Status != http.StatusBadGateway {
				t.Fatalf("reset after %q: got %v, want 502", raw, err)
			}
		case streamErr:
			if oe == nil || oe.Status != http.StatusBadGateway || oe.Code != "upstream_error" {
				t.Fatalf("error event in %q: got %v, want 502 upstream_error", raw, err)
			}
		case done:
			if err != nil {
				t.Fatalf("complete stream %q: got %v, want success", raw, err)
			}
		default:
			if oe == nil || oe.Status != http.StatusBadGateway || oe.Code != "upstream_stream_interrupted" {
				t.Fatalf("incomplete stream %q: got %v, want 502 upstream_stream_interrupted", raw, err)
			}
		}
		if got := rec.Body.String(); got != wantOut.String() {
			t.Fatalf("client received %q, want %q", got, wantOut.String())
		}
		if (st.ttft != 0) != content {
			t.Fatalf("stream %q: ttft %v, content-bearing event present: %v", raw, st.ttft, content)
		}
	})
}

// splitEvents cuts raw the way relayStream's reader does: an event ends with
// a blank line; whatever follows the last blank line is one partial event.
func splitEvents(raw string) []string {
	var out []string
	var cur strings.Builder
	for len(raw) > 0 {
		i := strings.IndexByte(raw, '\n')
		var line string
		if i < 0 {
			line, raw = raw, ""
		} else {
			line, raw = raw[:i+1], raw[i+1:]
		}
		cur.WriteString(line)
		if i >= 0 && strings.TrimSpace(line) == "" {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// TestProp_RelayStreamClientCancelIs499: once the client has gone away,
// whatever the upstream does next (keeps the stream open, ends it early or
// breaks it), the relay reports 499 client_disconnected, never a 502 that
// would be billed to the upstream (#20, 1046850).
func TestProp_RelayStreamClientCancelIs499(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfN(rapid.SampledFrom([]string{"content", "usage", "comment", "garbage", "nullfin"}), 0, 5).Draw(t, "events")
		after := rapid.SampledFrom([]string{"open", "eof", "reset"}).Draw(t, "after")
		pr, pw := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for _, n := range names {
				if _, err := io.WriteString(pw, propEvents[n]); err != nil {
					break
				}
			}
			cancel()
			switch after {
			case "eof":
				pw.Close()
			case "reset":
				pw.CloseWithError(errors.New("connection reset by peer"))
			}
		}()
		st := &reqState{w: httptest.NewRecorder(), start: time.Now()}
		_, err := (&Pipeline{}).relayStream(ctx, st, &http.Response{Body: pr}, false, 0)
		pw.Close()
		var oe *oai.Error
		if !errors.As(err, &oe) || oe.Status != StatusClientClosedRequest || oe.Code != CodeClientDisconnected {
			t.Fatalf("client canceled after %v then upstream %s: got %v, want 499 %s", names, after, err, CodeClientDisconnected)
		}
	})
}

// TestProp_UpstreamFailureStatus: a provider failure keeps the provider's own
// status; with no upstream response it is 499 when the client canceled and
// 502 otherwise, a deadline included (#20 1046850, 9347339: status 0 must not
// be recorded as success or 500).
func TestProp_UpstreamFailureStatus(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		status := 0
		if rapid.Bool().Draw(t, "hasStatus") {
			status = rapid.IntRange(300, 599).Draw(t, "status")
		}
		ctx := context.Background()
		var cancel context.CancelFunc
		mode := rapid.SampledFrom([]string{"live", "canceled", "deadline", "canceledCause"}).Draw(t, "ctx")
		switch mode {
		case "canceled":
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		case "canceledCause":
			var cc context.CancelCauseFunc
			ctx, cc = context.WithCancelCause(ctx)
			cc(errors.New("client went away"))
		case "deadline":
			ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
			defer cancel()
		}
		got := statusOf(ctx, &provider.UpstreamError{Status: status, Err: errors.New("x")})
		want := status
		if status == 0 {
			want = http.StatusBadGateway
			if mode == "canceled" || mode == "canceledCause" {
				want = StatusClientClosedRequest
			}
		}
		if got != want {
			t.Fatalf("status %d ctx %s: got %d want %d", status, mode, got, want)
		}
	})
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// TestProp_BodyReadErrorClassification: a request body read failure is 413
// only when the size limit was hit, 499 when the client canceled (by error or
// context), and 408 otherwise, however deeply the error is wrapped (355aa73:
// every read failure was reported as 413; #20).
func TestProp_BodyReadErrorClassification(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.SampledFrom([]string{"maxbytes", "canceled", "deadline", "eof", "timeout", "other"}).Draw(t, "base")
		var err error
		switch base {
		case "maxbytes":
			err = &http.MaxBytesError{Limit: int64(rapid.IntRange(1, 1<<20).Draw(t, "limit"))}
		case "canceled":
			err = context.Canceled
		case "deadline":
			err = context.DeadlineExceeded
		case "eof":
			err = io.ErrUnexpectedEOF
		case "timeout":
			err = timeoutErr{}
		default:
			err = os.ErrClosed
		}
		for i := rapid.IntRange(0, 3).Draw(t, "wraps"); i > 0; i-- {
			err = fmt.Errorf("read body: %w", err)
		}
		ctx := context.Background()
		ctxCanceled := rapid.Bool().Draw(t, "ctxCanceled")
		if ctxCanceled {
			c, cancel := context.WithCancel(ctx)
			cancel()
			ctx = c
		}
		oe := BodyReadError(ctx, err)
		want := http.StatusRequestTimeout
		switch {
		case base == "maxbytes":
			want = http.StatusRequestEntityTooLarge
		case base == "canceled" || ctxCanceled:
			want = StatusClientClosedRequest
		}
		if oe.Status != want {
			t.Fatalf("%v (ctx canceled %v): got %d %s, want %d", err, ctxCanceled, oe.Status, oe.Code, want)
		}
	})
}

// TestProp_TTFTMeasuredFromEndOfUpload: time to first token is measured
// from the end of the request body read, never from the start of the request,
// for streamed and buffered responses; a request whose body was never fully
// read falls back to the request start (#22 8d95211, #24 226c64a).
func TestProp_TTFTMeasuredFromEndOfUpload(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		upload := time.Duration(rapid.IntRange(1, 600).Draw(t, "uploadSec")) * time.Second
		now := time.Now()
		st := &reqState{w: httptest.NewRecorder(), start: now.Add(-upload)}
		readDone := rapid.Bool().Draw(t, "bodyDone")
		if readDone {
			st.bodyDone = now.Add(-time.Duration(rapid.IntRange(0, 50).Draw(t, "sinceBodyMS")) * time.Millisecond)
		}
		p := &Pipeline{}
		var err error
		if rapid.Bool().Draw(t, "stream") {
			body := propEvents["comment"] + propEvents["content"] + propEvents["finish"] + propEvents["done"]
			_, err = p.relayStream(context.Background(), st, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, false, 0)
		} else {
			body := `{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
			_, err = p.relayBuffered(context.Background(), st, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, "", rapid.Bool().Draw(t, "clientStream"), false)
		}
		if err != nil {
			t.Fatal(err)
		}
		since := time.Since(now)
		if readDone {
			if st.ttft > since+50*time.Millisecond+time.Second/2 {
				t.Fatalf("ttft %v includes the %v upload", st.ttft, upload)
			}
		} else if st.ttft < upload {
			t.Fatalf("ttft %v without a finished body read is shorter than the time since request start %v", st.ttft, upload)
		}
	})
}
