//go:build invariants_cex

package redact

// 反例测试（gatehouse-core）。每个测试在当前代码上失败，失败即“复现成功”。
// 运行：go test -tags invariants_cex ./internal/redact/ -run TestCex -v

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/redact/rules"
)

// byteSpan 返回 sub 在 text 中第一次出现的字节区间。
func byteSpan(text, sub string) (int, int) {
	i := strings.Index(text, sub)
	return i, i + len(sub)
}

// CEX-R1：检测器插件返回的类别名不是 [A-Z]+(_[A-Z]+)* 形式（小写、含数字、中文）时，
// 占位符能生成却永远无法回填（RestoreText 用大写规范形查桶 / 正则不接受数字与中文）。
// 期望：mask→restore 往返恒等。实际：占位符原样留给用户。
func TestCexPluginKindNotRestorable(t *testing.T) {
	for _, kind := range []string{"person", "ADDR2", "人名", "Person"} {
		text := "客户 张三丰 来电"
		s, e := byteSpan(text, "张三丰")
		det := &fakeDet{name: "ner", fn: func(string) ([]Finding, error) {
			return []Finding{{Kind: kind, Start: s, End: e, Source: "ner"}}, nil
		}}
		eng, err := New(config.Redaction{}, []ExternalDetector{det}, nil)
		if err != nil {
			t.Fatal(err)
		}
		req := overlapReq(text)
		if _, err := eng.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
			t.Fatal(err)
		}
		masked := invUserText(req)
		got, _ := RestoreText(masked, eng.Vault.Bucket("u\x00s"), nil)
		if got != text {
			t.Errorf("kind %q: masked %q restored to %q, want %q", kind, masked, got, text)
		}
	}
}

// CEX-R2：PHONE 规范化只保留 ASCII 数字。检测器插件（如 astrlink 的 phone=PHONE）报出的
// 全角/中文数字电话规范化后都是空串，于是不同号码得到同一个占位符，桶里后写的值覆盖先写的，
// 回填时把 B 的号码填到 A 的位置。
func TestCexPhoneNormalizeCollapsesDistinctValues(t *testing.T) {
	a, b := "１３８００１３８０００", "１３９１１２２３３４４"
	text := "甲 " + a + " 乙 " + b
	sa, ea := byteSpan(text, a)
	sb, eb := byteSpan(text, b)
	det := &fakeDet{name: "ner", fn: func(string) ([]Finding, error) {
		return []Finding{{Kind: "PHONE", Start: sa, End: ea, Source: "ner"}, {Kind: "PHONE", Start: sb, End: eb, Source: "ner"}}, nil
	}}
	eng, err := New(config.Redaction{}, []ExternalDetector{det}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := overlapReq(text)
	if _, err := eng.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	masked := invUserText(req)
	got, _ := RestoreText(masked, eng.Vault.Bucket("u\x00s"), nil)
	if got != text {
		t.Fatalf("distinct phones share a placeholder:\n masked  %q\n restored %q\n want     %q", masked, got, text)
	}
}

// CEX-R3：规则检测器的手机号只认 ASCII 数字与 ASCII 空格/连字符分隔。全角数字、
// 不换行空格（NBSP，网页/Word 复制常见）、零宽空格都能让手机号原样出站。
func TestCexPhoneUnicodeBypass(t *testing.T) {
	d := rules.New(nil)
	for _, s := range []string{
		"电话 １３８００１３８０００",                 // 全角数字
		"电话 138 0013 8000",          // NBSP 分隔
		"电话 138​0013​8000",          // 零宽空格
		"电话 138.0013.8000",                    // 点分隔
	} {
		if len(d.Detect(s)) == 0 {
			t.Errorf("phone not detected in %q", s)
		}
	}
}

// CEX-R4：银行卡正则贪婪吞并相邻的“空格+1~3 位数字”或前面的“4 位数字+空格”，
// 整段 Luhn 校验失败后不再尝试更短的匹配，真实卡号漏检。
func TestCexBankCardAdjacentDigits(t *testing.T) {
	d := rules.New(nil)
	card := "6214830212345671" // Luhn 正确
	if !hasKind(d.Detect("卡号 "+card+" 到期"), rules.BankCard) {
		t.Fatal("precondition: card alone must be detected")
	}
	for _, s := range []string{
		"卡号 " + card + " 12月到期",
		"账户 0001 " + card,
	} {
		if !hasKind(d.Detect(s), rules.BankCard) {
			t.Errorf("bank card not detected in %q", s)
		}
	}
}

func hasKind(fs []rules.Finding, k string) bool {
	for _, f := range fs {
		if f.Kind == k {
			return true
		}
	}
	return false
}

// CEX-R5：tool_calls 参数里的 JSON 对象键从不脱敏（只扫描值；键只作为上下文前缀，
// 落在前缀内的命中被裁掉）。键里的手机号/邮箱/词典词原样出站。
func TestCexToolArgumentObjectKeysNotRedacted(t *testing.T) {
	eng := invEngine(t, nil)
	args := `{"contacts":{"13800138000":"张三","alice@example.com":"x"},"ZephyrCorp":1}`
	req := oai.Object{"messages": []any{map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
		map[string]any{"id": "t1", "type": "function", "function": map[string]any{"name": "save", "arguments": args}},
	}}}}
	if _, err := eng.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	out := string(oai.Encode(req))
	for _, v := range []string{"13800138000", "alice@example.com", invTerm} {
		if strings.Contains(out, v) {
			t.Errorf("%q left unredacted in outbound request: %s", v, out)
		}
	}
}

// CEX-R6（设计如此，但风险高）：历史消息的 thinking/reasoning_content 不跑检测，只替换
// 别处已脱敏的值。Anthropic 入口的 thinking 块、Responses 入口的 reasoning 项都会变成
// reasoning_content，其中独有的敏感值原样出站。
func TestCexReasoningOnlyValueNotRedacted(t *testing.T) {
	eng := invEngine(t, nil)
	req := oai.Object{"messages": []any{
		map[string]any{"role": "user", "content": "帮我联系客户"},
		map[string]any{"role": "assistant", "content": "好的", "reasoning_content": "客户电话是 13800138000，邮箱 bob@example.com"},
		map[string]any{"role": "user", "content": "继续"},
	}}
	if _, err := eng.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	out := string(oai.Encode(req))
	for _, v := range []string{"13800138000", "bob@example.com"} {
		if strings.Contains(out, v) {
			t.Errorf("%q in reasoning_content sent raw: %s", v, out)
		}
	}
}

// CEX-R7：walkRequest 只认对象形式的 message 与 type=="text" 的内容片段。非对象的
// messages 元素、字符串形式的片段、type 为 input_text/refusal 等的片段、message 的 name
// 字段都不扫描，原样随请求发往外部模型。
func TestCexUnscannedMessageShapes(t *testing.T) {
	eng := invEngine(t, nil)
	req := oai.Object{"messages": []any{
		"13800138000",
		map[string]any{"role": "user", "content": []any{
			"13900139000",
			map[string]any{"type": "input_text", "text": "13700137000"},
			map[string]any{"type": "refusal", "refusal": "13600136000"},
		}},
		map[string]any{"role": "user", "name": "alice@example.com", "content": "hi"},
	}}
	if _, err := eng.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	out := string(oai.Encode(req))
	for _, v := range []string{"13800138000", "13900139000", "13700137000", "13600136000", "alice@example.com"} {
		if strings.Contains(out, v) {
			t.Errorf("%q sent raw", v)
		}
	}
}

// CEX-R8：检测结果缓存以（插件名, 文本）为键，进程级、跨快照共享。热重载把同名检测器
// 换成新版本/新参数（例如新增类别映射或调低 -min）后，此前见过的文本（多轮历史每轮都重发）
// 继续用旧结果，新检测器不会被调用，漏检持续到 LRU 淘汰或重启。
func TestCexDetectCacheStaleAfterPluginChange(t *testing.T) {
	text := "客户 张三丰 来电"
	s, e := byteSpan(text, "张三丰")
	cache := NewDetectCache(16)
	old := &fakeDet{name: "ner", fn: func(string) ([]Finding, error) { return nil, nil }}
	e1, _ := New(config.Redaction{}, []ExternalDetector{old}, nil)
	e1.Cache = cache
	if _, err := e1.Apply(context.Background(), overlapReq(text), ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	// 热重载：同名插件换成能识别人名的新版本（server.go 的 buildSnapshot 沿用同一个 detectCache）
	upgraded := &fakeDet{name: "ner", fn: func(string) ([]Finding, error) {
		return []Finding{{Kind: "PERSON", Start: s, End: e, Source: "ner"}}, nil
	}}
	e2, _ := New(config.Redaction{}, []ExternalDetector{upgraded}, nil)
	e2.Cache = cache
	req := overlapReq(text)
	if _, err := e2.Apply(context.Background(), req, ModeMask, []byte("k"), "u\x00s"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(invUserText(req), "张三丰") {
		t.Fatalf("upgraded detector never called (calls=%d); name still sent raw: %q", upgraded.calls, invUserText(req))
	}
}

// CEX-R9：检测器插件出错时错误文本原样进入审计 alerts（on_error: rules_only）。宿主对 provider
// 插件特意只保留状态码（“plugin error text may echo the request”），对检测器却没有，
// 插件错误里回显的原文就写进了审计记录，违反“审计只记类别与计数”。
func TestCexDetectorErrorTextInAudit(t *testing.T) {
	det := &fakeDet{name: "ner", fn: func(text string) ([]Finding, error) {
		return nil, &echoErr{text}
	}}
	eng, _ := New(config.Redaction{Sources: map[string]config.RedactionSource{"ner": {OnError: OnErrorRulesOnly}}}, []ExternalDetector{det}, nil)
	eng.Cache = nil
	res, err := eng.Apply(context.Background(), overlapReq("身份证号码是 秘密内容ABC"), ModeMask, []byte("k"), "u\x00s")
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(res.Report)
	if strings.Contains(string(js), "秘密内容ABC") {
		t.Fatalf("audit report carries request text: %s", js)
	}
}

type echoErr struct{ text string }

func (e *echoErr) Error() string { return "tokenizer failed on input: " + e.text }
