package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

const g14Config = `
listen: {{LISTEN}}
mode: personal
providers:
  - name: ds
    base_url: %s
    target: local
    models: [deepseek-chat, vision]
default_group: main
routing_groups:
  main:
    members: [ds/deepseek-chat]
  smart:
    members: [ds/deepseek-chat]
    classifier: ds/deepseek-chat
    classifier_timeout: 2s
    rules:
      - name: look
        intent: "看图、识别截图"
        use: ds/vision
model_aliases:
  - match: "gpt-*"
    use: ds/deepseek-chat
  - match: "vision-*"
    use: smart
redaction:
  mode_by_target: { local: mask }
  categories: { phone: mask, id_card: mask }
`

// g14Phone sits right after an image payload on the same line.
const g14Phone = "13698765432"

// g14DataURI returns a PNG data URI whose base64 payload is payloadLen bytes.
func g14DataURI(seed int64, payloadLen int) string {
	raw := make([]byte, payloadLen*3/4)
	rand.New(rand.NewSource(seed)).Read(raw)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
}

func TestG14ToolImages(t *testing.T) {
	t.Parallel()
	rep := newReport(t, "G14-tool-images", "G14 工具图片与大 base64（issue #11）",
		"本地目标开启 `mask` 脱敏。`/v1/responses` 一轮内 4 个并行工具调用分别以内容数组、单个图片对象、JSON 编码字符串、内嵌 data URI 文本返回图片，并带 Codex Desktop 的 `additional_tools` 输入项；另以 Chat Completions 发送夹着 ~3 MB base64 图片的文本。断言假上游收到的消息结构、脱敏结果与耗时。")
	fake := startFake(t, "ds")
	var classified []string
	fake.Classify = func(u string) string {
		classified = append(classified, u)
		if strings.Contains(u, "看图") {
			return "1"
		}
		return "0"
	}
	g := startGateway(t, fmt.Sprintf(g14Config, fake.URL), nil)
	hdr := map[string]string{"Authorization": "Bearer " + g.Token}

	big := g14DataURI(1, 3<<20)
	smallB := g14DataURI(2, 8<<10)
	smallC := g14DataURI(3, 8<<10)
	smallD := g14DataURI(4, 8<<10)
	jsonC, _ := json.Marshal([]any{
		map[string]any{"type": "input_text", "text": "截图 C"},
		map[string]any{"type": "input_image", "image_url": smallC},
	})
	call := func(id string) map[string]any {
		return map[string]any{"type": "function_call", "call_id": id, "name": "screenshot", "arguments": "{}"}
	}
	start := time.Now()
	r := postJSON(t, g.URL+"/responses", hdr, map[string]any{
		"model": "gpt-5",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "看图"},
			map[string]any{"type": "additional_tools", "tools": []any{
				map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}},
			}},
			call("call_a"), call("call_b"), call("call_c"), call("call_d"), call("call_e"), call("call_f"), call("call_g"),
			map[string]any{"type": "function_call_output", "call_id": "call_a", "output": []any{
				map[string]any{"type": "input_text", "text": "截图 A，联系 " + g2Phone},
				map[string]any{"type": "input_image", "image_url": big},
			}},
			map[string]any{"type": "function_call_output", "call_id": "call_b", "output": map[string]any{
				"type": "input_image", "image_url": map[string]any{"url": smallB, "detail": "high"},
			}},
			map[string]any{"type": "function_call_output", "call_id": "call_c", "output": string(jsonC)},
			map[string]any{"type": "function_call_output", "call_id": "call_d", "output": "日志 D " + smallD + " 结束"},
			map[string]any{"type": "function_call_output", "call_id": "call_e", "output": `[{"type":"image","url":"https://example.com/shot.png"},{"type":"resource","resource":{"uri":"file:///report.txt","text":"important tool result"}}]`},
			map[string]any{"type": "function_call_output", "call_id": "call_f", "output": map[string]any{
				"type": "image", "mimeType": "image/png", "data": strings.TrimPrefix(smallD, "data:image/png;base64,"),
			}},
			map[string]any{"type": "function_call_output", "call_id": "call_g", "output": map[string]any{"type": "image", "ref": "shot-7"}},
			map[string]any{"type": "message", "role": "user", "content": "继续"},
		},
		"tools": []any{map[string]any{"type": "function", "name": "screenshot", "parameters": map[string]any{"type": "object"}}},
	})
	respElapsed := time.Since(start)
	rep.Check("Responses 含 `additional_tools` 输入项与 7 路工具输出返回 200", r.Status == 200, "status=%d body=%.200s", r.Status, r.Raw)
	if r.Status != 200 {
		t.FailNow()
	}

	reqs := fake.ChatRequests()
	up := reqs[len(reqs)-1]
	upMsgs, _ := up["messages"].([]any)
	var roles []string
	for _, m := range upMsgs {
		roles = append(roles, fmt.Sprint(m.(map[string]any)["role"]))
	}
	wantRoles := "system,user,assistant,tool,tool,tool,tool,tool,tool,tool,user,user" // system: the placeholder hint (the request was masked)
	rep.Check("消息顺序：7 条 tool 紧跟 assistant.tool_calls，图片在其后的一条 user 消息里",
		strings.Join(roles, ",") == wantRoles, "roles=%s", strings.Join(roles, ","))
	if strings.Join(roles, ",") != wantRoles {
		t.FailNow()
	}
	upMsgs = upMsgs[1:] // the hint

	toolText := map[string]string{}
	toolOK := true
	for _, m := range upMsgs[2:9] {
		mo := m.(map[string]any)
		s, isStr := mo["content"].(string)
		toolText[fmt.Sprint(mo["tool_call_id"])] = s
		if !isStr || strings.Contains(s, "data:image/") {
			toolOK = false
		}
	}
	rep.Check("tool 消息只含纯文本，无 base64",
		toolOK && strings.HasPrefix(toolText["call_a"], "截图 A") && strings.Contains(toolText["call_b"], "image returned by tool") &&
			toolText["call_c"] == "截图 C" && toolText["call_d"] == "日志 D [image] 结束" && strings.Contains(toolText["call_e"], `"text":"important tool result"`) &&
			strings.Contains(toolText["call_f"], "image returned by tool") && toolText["call_g"] == `{"ref":"shot-7","type":"image"}`,
		"a=%q b=%q c=%q d=%q e=%q f=%q g=%q", toolText["call_a"], toolText["call_b"], toolText["call_c"], toolText["call_d"], toolText["call_e"], toolText["call_f"], toolText["call_g"])
	rep.Check("tool 文本中的手机号仍被脱敏",
		!strings.Contains(toolText["call_a"], g2Phone), "a=%q", toolText["call_a"])

	var urls []string
	var detailB string
	parts, _ := upMsgs[9].(map[string]any)["content"].([]any)
	for _, p := range parts {
		po := p.(map[string]any)
		if po["type"] == "image_url" {
			iu := po["image_url"].(map[string]any)
			u := fmt.Sprint(iu["url"])
			urls = append(urls, u)
			if u == smallB {
				detailB = fmt.Sprint(iu["detail"])
			}
		}
	}
	rep.Check("6 张图片原样进入 user 消息的 image_url 块（含 detail、JSON 字符串里的 `image`+`url`、MCP `data`+`mimeType`）；无法转换的图片对象和未识别的内容块保留为 JSON 文本",
		len(urls) == 6 && urls[0] == big && urls[1] == smallB && urls[2] == smallC && urls[3] == smallD &&
			urls[4] == "https://example.com/shot.png" && urls[5] == smallD && detailB == "high",
		"images=%d big_intact=%v detail_b=%q", len(urls), len(urls) > 0 && urls[0] == big, detailB)

	var toolNames []string
	upTools, _ := up["tools"].([]any)
	for _, tl := range upTools {
		fn, _ := tl.(map[string]any)["function"].(map[string]any)
		toolNames = append(toolNames, fmt.Sprint(fn["name"]))
	}
	rep.Check("`additional_tools` 中的函数工具并入上游 tools",
		strings.Join(toolNames, ",") == "screenshot,lookup", "tools=%s", strings.Join(toolNames, ","))

	// A tool continuation (the request ends with tool output) must still be
	// routed by the user's own request, not by the image carrier message.
	classified = nil
	rr := postJSON(t, g.URL+"/responses", hdr, map[string]any{
		"model": "vision-1",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "看图：这张截图里有什么"},
			call("call_r"),
			map[string]any{"type": "function_call_output", "call_id": "call_r", "output": []any{
				map[string]any{"type": "input_image", "image_url": smallB},
			}},
		},
		"tools": []any{map[string]any{"type": "function", "name": "screenshot", "parameters": map[string]any{"type": "object"}}},
	})
	rep.Check("工具续轮按用户原话分类路由，不被图片承载消息替代",
		rr.Status == 200 && header(rr, "X-Gatehouse-Rule") == "look" && header(rr, "X-Gatehouse-Model") == "ds/vision" &&
			len(classified) == 1 && strings.Contains(classified[0], "看图"),
		"status=%d rule=%s model=%s classifier_saw=%q", rr.Status, header(rr, "X-Gatehouse-Rule"), header(rr, "X-Gatehouse-Model"), classified)

	// Inline ~3 MB base64 inside plain text with PII on both sides, including
	// PII right after the payload on the same line and after a line-wrapped
	// payload.
	wrapped := g14DataURI(5, 4<<10)
	var wb strings.Builder
	payload := strings.TrimPrefix(wrapped, "data:image/png;base64,")
	wb.WriteString("data:image/png;base64,")
	for len(payload) > 76 {
		wb.WriteString(payload[:76] + "\n")
		payload = payload[76:]
	}
	wb.WriteString(payload)
	text := "联系 " + g2Phone + " 看图 " + big + " " + g14Phone + " 身份证 " + g2ID + "\n" + wb.String() + "\n" + g2Phone + " 结束"
	start = time.Now()
	rc := g.Chat(t, g.Token, map[string]any{"model": "ds/deepseek-chat", "messages": msgs("user", text)}, nil)
	chatElapsed := time.Since(start)
	reqs = fake.ChatRequests()
	sent := lastUser(reqs[len(reqs)-1])
	rep.Check("Chat 文本内 3 MB base64 在 mask 模式下不拖慢请求（< 1s，修复前本机 1.29s、线上 90s）",
		rc.Status == 200 && chatElapsed < time.Second, "status=%d elapsed=%s", rc.Status, chatElapsed.Round(time.Millisecond))
	rep.Check("base64 前后（含紧跟同行、换行包裹图片之后）的手机号、身份证仍被脱敏，图片数据原样保留",
		!strings.Contains(sent, g2Phone) && !strings.Contains(sent, g14Phone) && !strings.Contains(sent, g2ID) &&
			strings.Contains(sent, big) && strings.Contains(sent, wb.String()),
		"phone_masked=%v trailing_phone_masked=%v id_masked=%v image_intact=%v wrapped_intact=%v",
		!strings.Contains(sent, g2Phone), !strings.Contains(sent, g14Phone), !strings.Contains(sent, g2ID), strings.Contains(sent, big), strings.Contains(sent, wb.String()))

	// A long agent history (~2 MB of code and logs) with PII in a few tool
	// outputs: the rule pack only runs its regexps where they could match.
	var hist []any
	hist = append(hist, map[string]any{"type": "message", "role": "user", "content": "修复这个仓库里的 bug"})
	for i := 0; i < 540; i++ {
		id := fmt.Sprintf("call_h%d", i)
		out := strings.Repeat("func (p *Pipeline) Serve(w http.ResponseWriter, r *http.Request) {\n\t// 处理请求 id=42 port 8080\n}\n", 40) +
			fmt.Sprintf("2026-11-23 10:00:%02d INFO request_id=%d latency_ms=%d\n", i%60, 100000+i, i*7)
		if i%100 == 7 {
			out += "联系人 " + g2Phone + " 身份证 " + g2ID + "\n"
		}
		hist = append(hist,
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "我先看一下文件 " + strings.Repeat("分析说明 ", 20)}}},
			map[string]any{"type": "function_call", "call_id": id, "name": "shell", "arguments": `{"command":["sed","-n","1,200p","internal/pipeline/pipeline.go"]}`},
			map[string]any{"type": "function_call_output", "call_id": id, "output": out},
		)
	}
	hist = append(hist, map[string]any{"type": "message", "role": "user", "content": "继续"})
	histBody, _ := json.Marshal(map[string]any{"model": "gpt-5", "input": hist})
	postJSON(t, g.URL+"/responses", hdr, map[string]any{"model": "gpt-5", "input": hist}) // warm up
	start = time.Now()
	rh := postJSON(t, g.URL+"/responses", hdr, map[string]any{"model": "gpt-5", "input": hist})
	histElapsed := time.Since(start)
	reqs = fake.ChatRequests()
	histUp := string(oaiEncode(reqs[len(reqs)-1]))
	rep.Check("~2 MB 代码/日志历史在 mask 模式下脱敏耗时可控（< 400ms，修复前本机约 0.7s），其中的手机号、身份证全部打码",
		rh.Status == 200 && histElapsed < 400*time.Millisecond && !strings.Contains(histUp, g2Phone) && !strings.Contains(histUp, g2ID) &&
			strings.Count(histUp, "{{PHONE_") >= 6,
		"status=%d body=%dKB elapsed=%s phone_left=%v id_left=%v phone_placeholders=%d", rh.Status, len(histBody)>>10, histElapsed.Round(time.Millisecond),
		strings.Contains(histUp, g2Phone), strings.Contains(histUp, g2ID), strings.Count(histUp, "{{PHONE_"))

	rep.Note("耗时（含 HTTP 往返与假上游）：Responses 多路工具图片 %s；Chat 内嵌 3 MB base64 %s；~2 MB 历史 %s。", respElapsed.Round(time.Millisecond), chatElapsed.Round(time.Millisecond), histElapsed.Round(time.Millisecond))
}

func oaiEncode(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
