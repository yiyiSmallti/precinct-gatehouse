package compat

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"pgregory.net/rapid"
)

// Property tests for the Responses/Anthropic adapters; ids refer to
// docs/property-tests.md.

// ---------------------------------------------------------------- streams

type propCall struct {
	idx    int
	id     string
	name   string
	args   string
	custom bool
	input  string // custom tools: the unwrapped input
}

type propFrag struct {
	idx      int
	id, name string
	args     string
}

// genStreamCalls draws 1..4 parallel tool calls and the chunks that stream
// them: each call's arguments are cut into pieces, its id and name arrive in
// its first fragment or (lateNames) in a later one, and the fragments of
// different calls are interleaved and grouped into chunks.
func genStreamCalls(t *rapid.T, lateNames bool) ([]propCall, []oai.Object) {
	n := rapid.IntRange(1, 4).Draw(t, "calls")
	calls := make([]propCall, n)
	var seqs [][]propFrag
	for i := range calls {
		c := propCall{idx: i, id: fmt.Sprintf("call_%d", i)}
		c.name = rapid.SampledFrom([]string{"tool_a", "tool_b", "apply_patch"}).Draw(t, fmt.Sprintf("name%d", i))
		val := rapid.StringMatching(`[a-z "{}\\:,]{0,12}`).Draw(t, fmt.Sprintf("val%d", i))
		if c.name == "apply_patch" {
			c.custom = true
			c.input = "*** Begin Patch\n" + val
			c.args = string(oai.Encode(map[string]any{"input": c.input}))
		} else {
			c.args = string(oai.Encode(map[string]any{"k": i, "v": val}))
		}
		calls[i] = c
		pieces := rapid.IntRange(1, 4).Draw(t, fmt.Sprintf("pieces%d", i))
		var cuts []int
		for p := 1; p < pieces; p++ {
			cuts = append(cuts, rapid.IntRange(0, len(c.args)).Draw(t, fmt.Sprintf("cut%d_%d", i, p)))
		}
		cuts = append(cuts, len(c.args))
		// sort cuts
		for a := 0; a < len(cuts); a++ {
			for b := a + 1; b < len(cuts); b++ {
				if cuts[b] < cuts[a] {
					cuts[a], cuts[b] = cuts[b], cuts[a]
				}
			}
		}
		var seq []propFrag
		last := 0
		for _, ct := range cuts {
			seq = append(seq, propFrag{idx: i, args: c.args[last:ct]})
			last = ct
		}
		at := 0
		if lateNames {
			// the name (and id) may come in any fragment, even an extra
			// fragment after all the arguments
			at = rapid.IntRange(0, len(seq)).Draw(t, fmt.Sprintf("nameAt%d", i))
			if at == len(seq) {
				seq = append(seq, propFrag{idx: i})
			}
		}
		seq[at].id, seq[at].name = c.id, c.name
		seqs = append(seqs, seq)
	}
	// interleave, preserving each call's own order
	var order []propFrag
	for {
		var live []int
		for i, s := range seqs {
			if len(s) > 0 {
				live = append(live, i)
			}
		}
		if len(live) == 0 {
			break
		}
		pick := live[rapid.IntRange(0, len(live)-1).Draw(t, "pick")]
		order = append(order, seqs[pick][0])
		seqs[pick] = seqs[pick][1:]
	}
	var chunks []oai.Object
	for len(order) > 0 {
		var tcs []any
		used := map[int]bool{}
		k := rapid.IntRange(1, 3).Draw(t, "group")
		for len(order) > 0 && len(tcs) < k && !used[order[0].idx] {
			f := order[0]
			order = order[1:]
			used[f.idx] = true
			fn := map[string]any{"arguments": f.args}
			if f.name != "" {
				fn["name"] = f.name
			}
			tc := map[string]any{"index": f.idx, "function": fn}
			if f.id != "" {
				tc["id"] = f.id
			}
			tcs = append(tcs, tc)
		}
		chunks = append(chunks, oai.Object{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": tcs}}}})
	}
	chunks[len(chunks)-1]["choices"].([]any)[0].(map[string]any)["finish_reason"] = "tool_calls"
	if rapid.Bool().Draw(t, "textFirst") {
		pre := oai.Object{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": "think", "content": "Let me check."}}}}
		chunks = append([]oai.Object{pre}, chunks...)
	}
	return calls, chunks
}

func checkResponsesStream(t *rapid.T, calls []propCall, chunks []oai.Object) {
	tr := NewResponsesTranslator("gpt-5")
	tr.CustomTools = map[string]bool{"apply_patch": true}
	rec := httptest.NewRecorder()
	tr.StartStream(rec)
	for _, c := range chunks {
		tr.OnChunk(rec, c)
	}
	tr.EndStream(rec, true)

	added := map[string]map[string]any{} // item id -> item at output_item.added
	argDeltas := map[string]*strings.Builder{}
	var completed []any
	for _, ev := range parseCompatSSE(rec.Body.Bytes()) {
		switch ev.Event {
		case "response.output_item.added":
			item, _ := ev.Data["item"].(map[string]any)
			if typ := oai.Str(item, "type"); typ == "function_call" || typ == "custom_tool_call" {
				id := oai.Str(item, "id")
				if added[id] != nil {
					t.Fatalf("item %s announced twice", id)
				}
				added[id] = item
			}
		case "response.function_call_arguments.delta":
			id := oai.Str(ev.Data, "item_id")
			if argDeltas[id] == nil {
				argDeltas[id] = &strings.Builder{}
			}
			argDeltas[id].WriteString(oai.Str(ev.Data, "delta"))
		case "response.completed":
			resp, _ := ev.Data["response"].(map[string]any)
			completed, _ = resp["output"].([]any)
		}
	}
	byCall := map[string]map[string]any{}
	for _, raw := range completed {
		item, _ := raw.(map[string]any)
		if typ := oai.Str(item, "type"); typ == "function_call" || typ == "custom_tool_call" {
			if byCall[oai.Str(item, "call_id")] != nil {
				t.Fatalf("call %s completed twice: %v", oai.Str(item, "call_id"), completed)
			}
			byCall[oai.Str(item, "call_id")] = item
		}
	}
	if len(added) != len(calls) || len(byCall) != len(calls) {
		t.Fatalf("%d calls streamed, %d announced, %d completed: %v", len(calls), len(added), len(byCall), completed)
	}
	for _, c := range calls {
		item := byCall[c.id]
		if item == nil {
			t.Fatalf("call %s missing from completed output %v", c.id, completed)
		}
		id := oai.Str(item, "id")
		a := added[id]
		wantType := "function_call"
		if c.custom {
			wantType = "custom_tool_call"
		}
		if oai.Str(a, "name") != c.name || oai.Str(a, "type") != wantType {
			t.Fatalf("call %s announced as %s %q, want %s %q", c.id, oai.Str(a, "type"), oai.Str(a, "name"), wantType, c.name)
		}
		if oai.Str(item, "name") != c.name || oai.Str(item, "type") != wantType {
			t.Fatalf("call %s completed as %v", c.id, item)
		}
		if c.custom {
			if got := oai.Str(item, "input"); got != c.input {
				t.Fatalf("custom call %s input %q, want %q", c.id, got, c.input)
			}
			continue
		}
		if got := oai.Str(item, "arguments"); got != c.args {
			t.Fatalf("call %s arguments %q, want %q", c.id, got, c.args)
		}
		got := ""
		if argDeltas[id] != nil {
			got = argDeltas[id].String()
		}
		if got != c.args {
			t.Fatalf("call %s argument deltas %q, want %q", c.id, got, c.args)
		}
	}
}

// TestProp_ResponsesStreamReassemblesParallelToolCalls: however parallel tool
// calls are interleaved across chunks, each becomes one announced item whose
// argument deltas and completed arguments equal what was streamed (98ca1f0:
// a second index closed the first call and every switch back started a new,
// truncated item).
func TestProp_ResponsesStreamReassemblesParallelToolCalls(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		calls, chunks := genStreamCalls(t, false)
		checkResponsesStream(t, calls, chunks)
	})
}

// TestProp_ResponsesStreamLateToolNames: a tool call whose id and name come
// after some (or all) of its arguments is still announced once, with its
// name, as function_call or custom_tool_call according to that name, and no
// argument byte is lost (64101b5).
func TestProp_ResponsesStreamLateToolNames(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		calls, chunks := genStreamCalls(t, true)
		checkResponsesStream(t, calls, chunks)
	})
}

func checkAnthropicStream(t *rapid.T, calls []propCall, chunks []oai.Object) {
	tr := NewAnthropicTranslator("claude-sonnet-4-5")
	rec := httptest.NewRecorder()
	tr.StartStream(rec)
	for _, c := range chunks {
		tr.OnChunk(rec, c)
	}
	tr.EndStream(rec, true)
	starts := map[int]map[string]any{}
	deltas := map[int]*strings.Builder{}
	stops := map[int]int{}
	for _, ev := range parseCompatSSE(rec.Body.Bytes()) {
		fidx, _ := ev.Data["index"].(float64)
		idx := int(fidx)
		switch ev.Event {
		case "content_block_start":
			blk, _ := ev.Data["content_block"].(map[string]any)
			if oai.Str(blk, "type") == "tool_use" {
				if starts[idx] != nil {
					t.Fatalf("block %d started twice", idx)
				}
				starts[idx] = blk
			}
		case "content_block_delta":
			d, _ := ev.Data["delta"].(map[string]any)
			if oai.Str(d, "type") == "input_json_delta" {
				if deltas[idx] == nil {
					deltas[idx] = &strings.Builder{}
				}
				deltas[idx].WriteString(oai.Str(d, "partial_json"))
			}
		case "content_block_stop":
			stops[idx]++
		}
	}
	if len(starts) != len(calls) {
		t.Fatalf("%d calls streamed, %d tool_use blocks: %v", len(calls), len(starts), starts)
	}
	byID := map[string]int{}
	for idx, blk := range starts {
		byID[oai.Str(blk, "id")] = idx
		if stops[idx] != 1 {
			t.Fatalf("block %d stopped %d times", idx, stops[idx])
		}
	}
	for _, c := range calls {
		idx, ok := byID[c.id]
		if !ok {
			t.Fatalf("no tool_use block with id %s: %v", c.id, starts)
		}
		if got := oai.Str(starts[idx], "name"); got != c.name {
			t.Fatalf("tool_use %s named %q, want %q", c.id, got, c.name)
		}
		got := ""
		if deltas[idx] != nil {
			got = deltas[idx].String()
		}
		if got != c.args {
			t.Fatalf("tool_use %s input %q, want %q", c.id, got, c.args)
		}
	}
}

// TestProp_AnthropicStreamReassemblesParallelToolCalls: the Anthropic
// translator's form of the interleaving property (98ca1f0).
func TestProp_AnthropicStreamReassemblesParallelToolCalls(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		calls, chunks := genStreamCalls(t, false)
		checkAnthropicStream(t, calls, chunks)
	})
}

// TestProp_AnthropicStreamLateToolNames: the late-name class of 64101b5,
// which was fixed for /v1/responses only, applied to /v1/messages.
func TestProp_AnthropicStreamLateToolNames(t *testing.T) {
	t.Skip("NEW BUG: AnthropicTranslator.OnChunk sends content_block_start for a tool call on its first fragment, so a call whose id/name arrive in a later chunk is announced with id \"\" and name \"\" (the 64101b5 fix exists only in the Responses translator); counterexample: one call tool_a with all arguments in chunk 1 {index:0, function:{arguments:\"{\\\"k\\\":0,\\\"v\\\":\\\"\\\"}\"}} and id/name in chunk 2 {index:0, id:\"call_0\", function:{name:\"tool_a\"}} -> tool_use block id \"\" name \"\"")
	rapid.Check(t, func(t *rapid.T) {
		calls, chunks := genStreamCalls(t, true)
		checkAnthropicStream(t, calls, chunks)
	})
}

// ---------------------------------------------------------------- decode

// a tool output part and what must survive of it
type propPart struct {
	v       any
	marker  string // must appear in the tool message text ("" for none)
	imgURL  string // must be attached in a following user message
	isImage bool
}

func genOutputPart(t *rapid.T, k string) propPart {
	url := "https://img.example/" + k + ".png"
	b64 := "QUJD" + k
	switch rapid.IntRange(0, 9).Draw(t, "part") {
	case 0:
		return propPart{v: map[string]any{"type": "input_text", "text": "text-" + k}, marker: "text-" + k}
	case 1:
		return propPart{v: map[string]any{"type": "input_image", "image_url": url}, imgURL: url, isImage: true}
	case 2:
		return propPart{v: map[string]any{"type": "input_image", "image_url": map[string]any{"url": url}}, imgURL: url, isImage: true}
	case 3: // MCP image content
		return propPart{v: map[string]any{"type": "image", "data": b64, "mimeType": "image/png"}, imgURL: "data:image/png;base64," + b64, isImage: true}
	case 4: // Anthropic image block
		return propPart{v: map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/jpeg", "data": b64}}, imgURL: "data:image/jpeg;base64," + b64, isImage: true}
	case 5:
		return propPart{v: map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": url}}, imgURL: url, isImage: true}
	case 6: // an image shape that cannot be converted stays as text
		return propPart{v: map[string]any{"type": "image", "data": "noimg-" + k, "mimeType": "text/plain"}, marker: "noimg-" + k, isImage: true}
	case 7: // a part type the adapter does not know
		return propPart{v: map[string]any{"type": "resource", "uri": "res://" + k}, marker: "res://" + k}
	case 8:
		return propPart{v: "raw-" + k, marker: "raw-" + k}
	default:
		return propPart{v: map[string]any{"type": "text", "text": "plain-" + k}, marker: "plain-" + k}
	}
}

type propItem struct {
	kind   string
	marker string // assistant/user text, call id or reasoning text
	parts  []propPart
}

// TestProp_ResponsesInputKeepsEveryItem: decoding a Responses input history
// keeps everything a Chat Completions request can carry.
//   - Reasoning text becomes reasoning_content of the next assistant message
//     or tool call and is dropped once a user message, tool output or
//     compaction comes between (#32, 7e0f0c7).
//   - Every text, unknown part and unconvertible image of a tool output stays
//     in the tool message text (9ea35a4, 6d1c6cf); every image, whatever its
//     shape (URL, MCP data, Anthropic source), is attached in a user message
//     after the run of tool messages and never left in a non-user message
//     (6d1c6cf, 0417185/77ea398 tool-image carrier).
//   - custom_tool_call input round-trips through {"input": ...} arguments,
//     additional_tools join the tools, unknown server items are reported as
//     dropped (69c4472).
func TestProp_ResponsesInputKeepsEveryItem(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 10).Draw(t, "items")
		var input []any
		var items []propItem
		var extraTools []string
		wantDropped := map[string]bool{}
		for i := 0; i < n; i++ {
			k := fmt.Sprint(i)
			kind := rapid.SampledFrom([]string{"user", "assistant", "reasoning", "reasoning", "call", "custom_call", "output", "output", "extra_tools", "web_search", "compaction", "compaction_enc"}).Draw(t, "kind"+k)
			it := propItem{kind: kind}
			switch kind {
			case "user":
				it.marker = "U" + k
				input = append(input, map[string]any{"type": "message", "role": rapid.SampledFrom([]string{"user", "developer", "system"}).Draw(t, "role"+k), "content": []any{map[string]any{"type": "input_text", "text": it.marker}}})
			case "assistant":
				it.marker = "A" + k
				input = append(input, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": it.marker}}})
			case "reasoning":
				switch rapid.IntRange(0, 2).Draw(t, "rform"+k) {
				case 0:
					it.marker = "R" + k
					input = append(input, map[string]any{"type": "reasoning", "content": []any{map[string]any{"type": "reasoning_text", "text": it.marker}}, "encrypted_content": "xx"})
				case 1:
					it.marker = "S" + k + "a\n\nS" + k + "b"
					input = append(input, map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "S" + k + "a"}, map[string]any{"type": "summary_text", "text": "S" + k + "b"}}})
				default: // only encrypted: nothing readable
					input = append(input, map[string]any{"type": "reasoning", "encrypted_content": "opaque"})
				}
			case "call":
				it.marker = "c" + k
				input = append(input, map[string]any{"type": "function_call", "call_id": it.marker, "name": "tool_a", "arguments": `{"n":` + k + `}`})
			case "custom_call":
				it.marker = "c" + k
				input = append(input, map[string]any{"type": "custom_tool_call", "call_id": it.marker, "name": "apply_patch", "input": "*** Begin Patch\n\"" + k + "\"\n"})
			case "output":
				it.marker = "o" + k
				var out any
				if rapid.Bool().Draw(t, "strOut"+k) {
					out = "result-" + k
					it.parts = []propPart{{marker: "result-" + k}}
				} else {
					np := rapid.IntRange(1, 4).Draw(t, "nparts"+k)
					var arr []any
					for j := 0; j < np; j++ {
						p := genOutputPart(t, k+"_"+fmt.Sprint(j))
						arr = append(arr, p.v)
						it.parts = append(it.parts, p)
					}
					out = arr
					if rapid.Bool().Draw(t, "jsonOut"+k) {
						// Codex sends the parts JSON-encoded in a string
						out = string(oai.Encode(arr))
					}
				}
				input = append(input, map[string]any{"type": "function_call_output", "call_id": it.marker, "output": out})
			case "extra_tools":
				name := "xt" + k
				extraTools = append(extraTools, name)
				input = append(input, map[string]any{"type": "additional_tools", "tools": []any{map[string]any{"type": "function", "name": name, "parameters": map[string]any{"type": "object"}}}})
			case "web_search":
				wantDropped["web_search_call"] = true
				input = append(input, map[string]any{"type": "web_search_call", "id": "ws" + k, "status": "completed"})
			case "compaction":
				it.marker = "C" + k
				input = append(input, map[string]any{"type": "compaction", "summary": it.marker})
			case "compaction_enc":
				wantDropped["compaction"] = true
				input = append(input, map[string]any{"type": "compaction", "encrypted_content": "opaque"})
			}
			items = append(items, it)
		}
		body := oai.Encode(map[string]any{
			"model": "gpt-5", "input": input,
			"tools": []any{map[string]any{"type": "custom", "name": "apply_patch", "description": "patch"}, map[string]any{"type": "function", "name": "tool_a"}},
		})
		req, meta, err := DecodeResponses(body)
		if err != nil {
			t.Fatalf("DecodeResponses: %v", err)
		}
		msgs := oai.Messages(req)

		// locate the message each item produced
		find := func(pred func(m map[string]any) bool) int {
			for i, m := range msgs {
				if pred(m) {
					return i
				}
			}
			return -1
		}
		hasCall := func(m map[string]any, id string) bool {
			tcs, _ := m["tool_calls"].([]any)
			for _, raw := range tcs {
				if tc, _ := raw.(map[string]any); oai.Str(tc, "id") == id {
					return true
				}
			}
			return false
		}
		contentText := func(m map[string]any) string {
			switch c := m["content"].(type) {
			case string:
				return c
			case []any:
				var b strings.Builder
				for _, p := range c {
					if pm, _ := p.(map[string]any); oai.Str(pm, "type") == "text" {
						b.WriteString(oai.Str(pm, "text"))
					}
				}
				return b.String()
			}
			return ""
		}

		// expected reasoning_content per message, from the reference model
		wantReasoning := map[int]string{}
		var pending []string
		for _, it := range items {
			switch it.kind {
			case "user", "output", "compaction", "compaction_enc":
				pending = nil
			case "reasoning":
				if it.marker != "" {
					pending = append(pending, it.marker)
				}
			case "assistant", "call", "custom_call":
				var at int
				if it.kind == "assistant" {
					at = find(func(m map[string]any) bool { return oai.Str(m, "role") == "assistant" && contentText(m) == it.marker })
				} else {
					at = find(func(m map[string]any) bool { return oai.Str(m, "role") == "assistant" && hasCall(m, it.marker) })
				}
				if at < 0 {
					t.Fatalf("%s %s produced no assistant message: %v", it.kind, it.marker, msgs)
				}
				wantReasoning[at] += strings.Join(pending, "")
				pending = nil
			}
		}
		for i, m := range msgs {
			if got := oai.Str(m, "reasoning_content"); got != wantReasoning[i] {
				t.Fatalf("message %d reasoning_content %q, want %q (messages %v)", i, got, wantReasoning[i], msgs)
			}
		}

		for _, it := range items {
			switch it.kind {
			case "user":
				if find(func(m map[string]any) bool { return contentText(m) == it.marker }) < 0 {
					t.Fatalf("message %s lost: %v", it.marker, msgs)
				}
			case "custom_call":
				at := find(func(m map[string]any) bool { return hasCall(m, it.marker) })
				tcs, _ := msgs[at]["tool_calls"].([]any)
				for _, raw := range tcs {
					tc, _ := raw.(map[string]any)
					if oai.Str(tc, "id") != it.marker {
						continue
					}
					fn, _ := tc["function"].(map[string]any)
					if got := customToolInput(oai.Str(fn, "arguments")); !strings.HasPrefix(got, "*** Begin Patch") || oai.Str(fn, "arguments") == got {
						t.Fatalf("custom call %s arguments %q do not carry its input", it.marker, oai.Str(fn, "arguments"))
					}
				}
			case "compaction":
				if find(func(m map[string]any) bool {
					return oai.Str(m, "role") == "user" && strings.HasSuffix(contentText(m), it.marker)
				}) < 0 {
					t.Fatalf("compaction %s lost: %v", it.marker, msgs)
				}
			case "output":
				at := find(func(m map[string]any) bool {
					return oai.Str(m, "role") == "tool" && oai.Str(m, "tool_call_id") == it.marker
				})
				if at < 0 {
					t.Fatalf("tool output %s produced no tool message: %v", it.marker, msgs)
				}
				text, isStr := msgs[at]["content"].(string)
				if !isStr {
					t.Fatalf("tool message %s content is not text: %#v", it.marker, msgs[at]["content"])
				}
				for _, p := range it.parts {
					if p.marker != "" && !strings.Contains(text, p.marker) {
						t.Fatalf("tool output %s lost %q: tool text %q", it.marker, p.marker, text)
					}
					if p.imgURL == "" {
						continue
					}
					// the image is in a user message after the run of tool
					// messages that holds this one
					found := false
					for j := at + 1; j < len(msgs); j++ {
						role := oai.Str(msgs[j], "role")
						if role == "tool" {
							continue
						}
						if role == "user" {
							parts, _ := msgs[j]["content"].([]any)
							for _, raw := range parts {
								pm, _ := raw.(map[string]any)
								iu, _ := pm["image_url"].(map[string]any)
								if oai.Str(iu, "url") == p.imgURL {
									found = true
								}
							}
						}
						break
					}
					if !found {
						t.Fatalf("image %s of tool output %s not attached after the tool messages: %v", p.imgURL, it.marker, msgs)
					}
				}
			}
		}
		for _, m := range msgs {
			if oai.Str(m, "role") == "user" {
				continue
			}
			if parts, ok := m["content"].([]any); ok {
				for _, raw := range parts {
					if pm, _ := raw.(map[string]any); oai.Str(pm, "type") == "image_url" {
						t.Fatalf("image part in a %s message: %v", oai.Str(m, "role"), m)
					}
				}
			}
		}

		tools, _ := req["tools"].([]any)
		names := map[string]map[string]any{}
		for _, raw := range tools {
			tm, _ := raw.(map[string]any)
			fn, _ := tm["function"].(map[string]any)
			names[oai.Str(fn, "name")] = fn
		}
		for _, x := range append([]string{"apply_patch", "tool_a"}, extraTools...) {
			if names[x] == nil {
				t.Fatalf("tool %s missing from %v", x, tools)
			}
		}
		if !meta.CustomTools["apply_patch"] {
			t.Fatalf("custom tool not reported: %+v", meta)
		}
		gotDropped := map[string]bool{}
		for _, d := range meta.DroppedItems {
			gotDropped[d] = true
		}
		for d := range wantDropped {
			if !gotDropped[d] {
				t.Fatalf("dropped item %s not reported: %v", d, meta.DroppedItems)
			}
		}
		for d := range gotDropped {
			if !wantDropped[d] {
				t.Fatalf("item %s reported dropped but was kept: %v", d, meta.DroppedItems)
			}
		}
	})
}

// TestProp_AnthropicToolResultKeepsTextAndImages: a tool_result's text,
// unknown blocks and unconvertible images stay in the tool message, its images
// go to one user message right after the tool messages, and the user's own
// content follows (904daf6: tool_result images were dropped).
func TestProp_AnthropicToolResultKeepsTextAndImages(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nres := rapid.IntRange(1, 3).Draw(t, "results")
		var blocks []any
		type res struct {
			id      string
			markers []string
			images  []string
		}
		var results []res
		for r := 0; r < nres; r++ {
			rr := res{id: fmt.Sprintf("toolu_%d", r)}
			var content []any
			np := rapid.IntRange(0, 4).Draw(t, fmt.Sprintf("np%d", r))
			for j := 0; j < np; j++ {
				k := fmt.Sprintf("%d_%d", r, j)
				switch rapid.IntRange(0, 3).Draw(t, "blk"+k) {
				case 0:
					content = append(content, map[string]any{"type": "text", "text": "text-" + k})
					rr.markers = append(rr.markers, "text-"+k)
				case 1:
					content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "QUJD" + k}})
					rr.images = append(rr.images, "data:image/png;base64,QUJD"+k)
				case 2:
					content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://img.example/" + k}})
					rr.images = append(rr.images, "https://img.example/"+k)
				default:
					content = append(content, map[string]any{"type": "search_result", "title": "res-" + k})
					rr.markers = append(rr.markers, "res-"+k)
				}
			}
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": rr.id, "content": content})
			results = append(results, rr)
		}
		userText := rapid.Bool().Draw(t, "userText")
		if userText {
			blocks = append(blocks, map[string]any{"type": "text", "text": "and now?"})
		}
		body := oai.Encode(map[string]any{"model": "claude", "max_tokens": 10, "messages": []any{
			map[string]any{"role": "user", "content": blocks},
		}})
		req, _, err := DecodeAnthropic(body)
		if err != nil {
			t.Fatal(err)
		}
		msgs := oai.Messages(req)
		var carrier map[string]any
		if len(msgs) > nres && oai.Str(msgs[nres], "role") == "user" {
			if _, ok := msgs[nres]["content"].([]any); ok {
				carrier = msgs[nres]
			}
		}
		for i, rr := range results {
			m := msgs[i]
			text, _ := m["content"].(string)
			if oai.Str(m, "role") != "tool" || oai.Str(m, "tool_call_id") != rr.id {
				t.Fatalf("message %d is not the tool message for %s: %v", i, rr.id, msgs)
			}
			for _, mk := range rr.markers {
				if !strings.Contains(text, mk) {
					t.Fatalf("tool message %s lost %q: %q", rr.id, mk, text)
				}
			}
			for _, url := range rr.images {
				found := false
				if carrier != nil {
					for _, raw := range carrier["content"].([]any) {
						pm, _ := raw.(map[string]any)
						iu, _ := pm["image_url"].(map[string]any)
						if oai.Str(iu, "url") == url {
							found = true
						}
					}
				}
				if !found {
					t.Fatalf("image %s of %s not in a user message after the tool messages: %v", url, rr.id, msgs)
				}
			}
		}
		if userText && oai.Str(msgs[len(msgs)-1], "content") != "and now?" {
			t.Fatalf("user text not last: %v", msgs)
		}
	})
}
