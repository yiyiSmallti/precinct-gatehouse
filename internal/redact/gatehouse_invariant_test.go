package redact

// 不变量测试（gatehouse-core 区域）。清单见 invariants/gatehouse-core.md。
// 这些测试在普通 `go test ./...` 下应全部通过；会失败的反例在
// gatehouse_invariant_cex_test.go（build tag invariants_cex）。

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
)

// ---------- 生成器 ----------

// invPhone 生成一个合法的大陆手机号（11 位，ASCII 数字）。
func invPhone(r *rand.Rand) string {
	b := []byte{'1', byte('3' + r.Intn(7))}
	for i := 0; i < 9; i++ {
		b = append(b, byte('0'+r.Intn(10)))
	}
	return string(b)
}

// invIDCard 生成带正确校验位的 18 位身份证号。
func invIDCard(r *rand.Rand) string {
	b := []byte{byte('1' + r.Intn(9))}
	for i := 0; i < 5; i++ {
		b = append(b, byte('0'+r.Intn(10)))
	}
	b = append(b, []byte(fmt.Sprintf("19%02d%02d%02d", r.Intn(100), 1+r.Intn(12), 1+r.Intn(28)))...)
	for i := 0; i < 3; i++ {
		b = append(b, byte('0'+r.Intn(10)))
	}
	w := []int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	sum := 0
	for i := 0; i < 17; i++ {
		sum += int(b[i]-'0') * w[i]
	}
	b = append(b, "10X98765432"[sum%11])
	return string(b)
}

// invBankCard 生成 62 开头、Luhn 正确的 16 位卡号。
func invBankCard(r *rand.Rand) string {
	d := []int{6, 2}
	for len(d) < 15 {
		d = append(d, r.Intn(10))
	}
	sum := 0
	for i := 0; i < 15; i++ { // 校验位在最右；从右数第 2 位起翻倍
		x := d[14-i]
		if i%2 == 0 {
			x *= 2
			if x > 9 {
				x -= 9
			}
		}
		sum += x
	}
	d = append(d, (10-sum%10)%10)
	var b strings.Builder
	for _, x := range d {
		b.WriteByte(byte('0' + x))
	}
	return b.String()
}

func invEmail(r *rand.Rand) string {
	const al = "abcdefghijklmnopqrstuvwxyz"
	n := func(k int) string {
		var b strings.Builder
		for i := 0; i < k; i++ {
			b.WriteByte(al[r.Intn(len(al))])
		}
		return b.String()
	}
	return n(3+r.Intn(5)) + "@" + n(3+r.Intn(5)) + ".com"
}

func invIP(r *rand.Rand) string {
	return fmt.Sprintf("10.%d.%d.%d", r.Intn(256), r.Intn(256), r.Intn(256))
}

const invTerm = "ZephyrCorp"

// invSecret 生成一个规则能识别的敏感值（每次调用值不同的概率极高）。
func invSecret(r *rand.Rand) string {
	switch r.Intn(6) {
	case 0:
		return invPhone(r)
	case 1:
		return invIDCard(r)
	case 2:
		return invBankCard(r)
	case 3:
		return invEmail(r)
	case 4:
		return invIP(r)
	}
	return invTerm
}

// 安全分隔符：两侧不会让检测边界失效（不含字母数字、@、点）。
var invSeps = []string{" ", "，", "\n", "：", "；", "（", "）", " | ", "。"}

// 任意填充：包含花括号、下划线、看起来像占位符的串、大小写字母、数字等，
// 用来检验回填的宽松匹配不会误伤非占位符文本。
// 注意：填充里不放孤立数字串——银行卡正则会把“卡号 + 空格 + 1~3 位数字”吞成一段再被
// Luhn 拒掉（见反例 CEX-R4），那是检测完整性问题，单独记录。
var invFiller = []string{"{", "}", "{{", "}}", "_", "PHONE_", "TERM_abcdefgh", "{PHONE_zzzzzzzz}", "ID_CARD_", "abc", "XYZ", "x", "的", "电话", "客户", " ", "\t", "\"", "\\", "é", "😀", "{{ NAME_ab12cd34 }}"}

func invRandomText(r *rand.Rand, withSecrets bool) (string, []string) {
	var b strings.Builder
	var secrets []string
	n := 1 + r.Intn(12)
	for i := 0; i < n; i++ {
		if withSecrets && r.Intn(3) == 0 {
			s := invSecret(r)
			b.WriteString(invSeps[r.Intn(len(invSeps))])
			b.WriteString(s)
			b.WriteString(invSeps[r.Intn(len(invSeps))])
			secrets = append(secrets, s)
			continue
		}
		b.WriteString(invFiller[r.Intn(len(invFiller))])
	}
	return b.String(), secrets
}

func invEngine(t testing.TB, ext []ExternalDetector) *Engine {
	t.Helper()
	e, err := New(config.Redaction{Terms: []string{invTerm}}, ext, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func invUserText(req oai.Object) string {
	return req["messages"].([]any)[0].(map[string]any)["content"].(string)
}

// ---------- INV-R1 / INV-R2：mask → restore 往返恒等，且注入值不出站 ----------

// INV-R1：任意文本（含大量形似占位符的填充）经 Apply(mask) 再 RestoreText
// 必须得到原文。INV-R2：以安全分隔符插入的规则类敏感值不得出现在改写后的文本中。
func TestInvRedactRestoreRoundTrip(t *testing.T) {
	e := invEngine(t, nil)
	r := rand.New(rand.NewSource(20261205))
	for it := 0; it < 5000; it++ {
		text, secrets := invRandomText(r, true)
		req := overlapReq(text)
		vk := fmt.Sprintf("u\x00s%d", it)
		if _, err := e.Apply(context.Background(), req, ModeMask, []byte("k"), vk); err != nil {
			t.Fatalf("iter %d: apply: %v", it, err)
		}
		masked := invUserText(req)
		for _, s := range secrets {
			if strings.Contains(masked, s) {
				t.Fatalf("iter %d: INV-R2 violated: %q still present in %q", it, s, masked)
			}
		}
		got, _ := RestoreText(masked, e.Vault.Bucket(vk), nil)
		if got != text {
			t.Fatalf("iter %d: INV-R1 violated:\n text   =%q\n masked =%q\n restore=%q", it, text, masked, got)
		}
	}
}

// INV-R3：没有任何桶命中时，宽松回填不改变文本（随机文本、随机桶内容）。
func TestInvRestoreNoHitIsIdentity(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	v := NewVault(0)
	b := v.Bucket("x")
	for i := 0; i < 50; i++ {
		b.Put(Placeholder([]byte("other-user"), "PHONE", invPhone(r)), invPhone(r))
	}
	for it := 0; it < 20000; it++ {
		s, _ := invRandomText(r, false)
		// 随机拼接若干形似占位符的串（哈希随机，几乎不可能命中）
		if r.Intn(2) == 0 {
			s += fmt.Sprintf("{{PHONE_%s}}", randHash(r))
		}
		got, n := RestoreText(s, b, nil)
		if n != 0 || got != s {
			t.Fatalf("INV-R3 violated on %q -> %q (n=%d)", s, got, n)
		}
	}
}

func randHash(r *rand.Rand) string {
	const al = "abcdefghijklmnopqrstuvwxyz234567"
	var b strings.Builder
	for i := 0; i < 8; i++ {
		b.WriteByte(al[r.Intn(len(al))])
	}
	return b.String()
}

// INV-R4：模型对占位符的常见改写（单层括号、去括号、大小写、括号内空白）
// 都回填为原值；独立词约束：嵌在更长单词里的裸 KIND_hash 不回填。
func TestInvRestoreTolerantForms(t *testing.T) {
	v := NewVault(0)
	b := v.Bucket("x")
	ph := Placeholder([]byte("k"), "PHONE", "13800138000")
	b.Put(ph, "13800138000")
	inner := strings.TrimSuffix(strings.TrimPrefix(ph, "{{"), "}}")
	for _, form := range []string{ph, "{" + inner + "}", inner, strings.ToLower(inner), strings.ToUpper(inner), "{{ " + inner + " }}", "{{" + inner + "}", "{" + inner + "}}"} {
		got, n := RestoreText("call "+form+" now", b, nil)
		if n != 1 || got != "call 13800138000 now" {
			t.Fatalf("form %q -> %q", form, got)
		}
	}
	for _, s := range []string{"X" + inner, inner + "9", "a_" + inner, inner + "_b"} {
		if got, n := RestoreText(s, b, nil); n != 0 {
			t.Fatalf("bare placeholder inside a word restored: %q -> %q", s, got)
		}
	}
}

// INV-R5（已证明）：Hint 中不存在任何占位符正则匹配，因此对任意桶 RestoreText(Hint)=Hint。
// RestoreText 只替换 placeholderRe 的匹配，匹配集合为空即对所有桶恒等——这是对
// 一条固定字符串的完整检查，不是抽样。
func TestInvHintHasNoPlaceholder(t *testing.T) {
	if m := placeholderRe.FindAllStringIndex(Hint, -1); len(m) != 0 {
		t.Fatalf("Hint contains placeholder-shaped text at %v", m)
	}
}

// INV-R6：内置类别（规则、词典与 astrlink 默认映射）生成的占位符恰为其规范形，
// 能被 RestoreText 找回。
func TestInvPlaceholderCanonicalBuiltinKinds(t *testing.T) {
	kinds := []string{"PHONE", "ID_CARD", "BANK_CARD", "USCC", "PLATE", "EMAIL", "IP", "DOMAIN", "SECRET", Term,
		"PERSON", "ADDRESS", "ACCOUNT", "NER_SECRET", "DATE", "NER_CARD"}
	r := rand.New(rand.NewSource(3))
	for _, k := range kinds {
		for i := 0; i < 200; i++ {
			val := invSecret(r)
			ph := Placeholder([]byte(fmt.Sprint(i)), k, val)
			m := placeholderRe.FindStringSubmatchIndex(ph)
			if m == nil || m[0] != 0 || m[1] != len(ph) {
				t.Fatalf("kind %s: placeholder %q not fully matched", k, ph)
			}
			if c := canonical(ph[m[2]:m[3]], ph[m[4]:m[5]]); c != ph {
				t.Fatalf("kind %s: canonical %q != %q", k, c, ph)
			}
		}
	}
}

// INV-R7：审计报告（Report）只含类别、计数、长度、动作，序列化后不含任何原值。
func TestInvReportCarriesNoValues(t *testing.T) {
	e := invEngine(t, nil)
	r := rand.New(rand.NewSource(11))
	for it := 0; it < 2000; it++ {
		text, secrets := invRandomText(r, true)
		res, err := e.Apply(context.Background(), overlapReq(text), ModeMask, []byte("k"), "u\x00s")
		if err != nil {
			t.Fatal(err)
		}
		js, _ := json.Marshal(res.Report)
		for _, s := range secrets {
			if s == invTerm {
				continue // 词典词条本身是配置，不是请求中的秘密；它也不应出现，但检查其余即可
			}
			if strings.Contains(string(js), s) {
				t.Fatalf("report leaks %q: %s", s, js)
			}
		}
	}
}

// fakeDet 是可编程的外部检测器（直接返回字节偏移的 Finding）。
type fakeDet struct {
	name  string
	fn    func(text string) ([]Finding, error)
	calls int
	mu    sync.Mutex
}

func (f *fakeDet) Name() string { return f.name }
func (f *fakeDet) Detect(_ context.Context, text string) ([]Finding, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.fn(text)
}

// INV-R8：重叠聚类语义。对随机重叠的外部检测结果与随机类别动作（mask 模式）：
// (a) 任一非 keep 结果的动作为 block ⇔ Apply 返回 400；
// (b) 未拦截时，每个 mask 动作结果覆盖的原文字节都落在某个占位符内（逐字节对齐检查）；
// (c) 往返恒等。
func TestInvClusterSemantics(t *testing.T) {
	acts := []string{"keep", "audit", "warn", "mask", "block"}
	kinds := []string{"AA", "BB", "CC", "DD", "EE"}
	r := rand.New(rand.NewSource(99))
	for it := 0; it < 4000; it++ {
		cats := map[string]string{}
		for _, k := range kinds {
			cats[strings.ToLower(k)] = acts[r.Intn(len(acts))]
		}
		n := 5 + r.Intn(40)
		const al = "abcdefghij -.,"
		var tb strings.Builder
		for i := 0; i < n; i++ {
			tb.WriteByte(al[r.Intn(len(al))])
		}
		text := tb.String()
		var fs []Finding
		for i := r.Intn(5); i > 0; i-- {
			s := r.Intn(n)
			e := s + 1 + r.Intn(n-s)
			fs = append(fs, Finding{Kind: kinds[r.Intn(len(kinds))], Start: s, End: e, Source: "ner"})
		}
		det := &fakeDet{name: "ner", fn: func(string) ([]Finding, error) { return fs, nil }}
		e, err := New(config.Redaction{Categories: cats, InternalDomains: []string{"zz-none-zz"}}, []ExternalDetector{det}, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.Cache = nil
		wantBlock := false
		for _, f := range fs {
			if cats[strings.ToLower(f.Kind)] == "block" {
				wantBlock = true
			}
		}
		req := overlapReq(text)
		vk := fmt.Sprintf("c%d", it)
		_, aerr := e.Apply(context.Background(), req, ModeMask, []byte("k"), vk)
		var re *Error
		gotBlock := aerr != nil && errorsAs(aerr, &re) && re.Status == 400
		if gotBlock != wantBlock {
			t.Fatalf("iter %d: block=%v want %v (findings %+v cats %v err %v)", it, gotBlock, wantBlock, fs, cats, aerr)
		}
		if wantBlock {
			continue
		}
		out := invUserText(req)
		b := e.Vault.Bucket(vk)
		restored, _ := RestoreText(out, b, nil)
		if restored != text {
			t.Fatalf("iter %d: round trip %q -> %q -> %q", it, text, out, restored)
		}
		covered := coveredBytes(out, b, len(text))
		for _, f := range fs {
			if cats[strings.ToLower(f.Kind)] != "mask" {
				continue
			}
			for i := f.Start; i < f.End; i++ {
				if !covered[i] {
					t.Fatalf("iter %d: byte %d of mask finding %+v not masked; text %q out %q", it, i, f, text, out)
				}
			}
		}
	}
}

// coveredBytes 把输出中命中桶的占位符映射回原文字节区间。
func coveredBytes(out string, b *Bucket, n int) []bool {
	cov := make([]bool, n)
	pos, last := 0, 0
	for _, ix := range placeholderRe.FindAllStringSubmatchIndex(out, -1) {
		v, ok := b.Get(canonical(out[ix[2]:ix[3]], out[ix[4]:ix[5]]))
		if !ok {
			continue
		}
		pos += ix[0] - last
		for i := pos; i < pos+len(v) && i < n; i++ {
			cov[i] = true
		}
		pos += len(v)
		last = ix[1]
	}
	return cov
}

// ---------- Vault ----------

// INV-V1：桶键不同则映射互不可见（RestoreText 只查自己的桶）。
func TestInvVaultBucketIsolation(t *testing.T) {
	e := invEngine(t, nil)
	r := rand.New(rand.NewSource(5))
	for it := 0; it < 500; it++ {
		p := invPhone(r)
		reqA := overlapReq("A 的电话 " + p)
		if _, err := e.Apply(context.Background(), reqA, ModeMask, []byte("k"), "userA\x00s"); err != nil {
			t.Fatal(err)
		}
		masked := invUserText(reqA)
		got, n := RestoreText(masked, e.Vault.Bucket("userB\x00s"), nil)
		if n != 0 || strings.Contains(got, p) {
			t.Fatalf("value of bucket A restored from bucket B: %q", got)
		}
	}
}

// fakeStore 记录写入顺序的 VaultStore。
type fakeStore struct {
	mu   sync.Mutex
	m    map[string]string
	fail bool
}

func (s *fakeStore) BucketID(key string) string { return "id:" + key }
func (s *fakeStore) Touch(string, time.Time, time.Duration) (bool, error) {
	return false, nil
}
func (s *fakeStore) Put(id, ph, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return fmt.Errorf("disk full")
	}
	s.m[id+"|"+ph] = v
	return nil
}
func (s *fakeStore) Get(id, ph string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[id+"|"+ph]
	return v, ok, nil
}
func (s *fakeStore) Count(id string) (int, error) { return 0, nil }
func (s *fakeStore) Sweep(time.Time) error         { return nil }

// INV-V2：并发 Put 同一占位符（规范化变体共享占位符的情形）后，存储中的值与内存中的值一致
// （wmu 保证写入顺序）。用 -race 跑。
func TestInvVaultPersistOrdering(t *testing.T) {
	for round := 0; round < 200; round++ {
		st := &fakeStore{m: map[string]string{}}
		v := NewVault(0)
		v.SetStore(st, nil)
		b := v.Bucket("k")
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					b.Put("{{EMAIL_aaaaaaaa}}", fmt.Sprintf("v%d-%d", g, i))
				}
			}(g)
		}
		wg.Wait()
		mem, _ := b.Get("{{EMAIL_aaaaaaaa}}")
		disk, _, _ := st.Get(b.id, "{{EMAIL_aaaaaaaa}}")
		if mem != disk {
			t.Fatalf("round %d: memory %q != store %q", round, mem, disk)
		}
	}
}

// INV-V3：存储写失败后不丢：下一次同值 Put 会重写（unsaved 重试）。
func TestInvVaultFailedWriteRetried(t *testing.T) {
	st := &fakeStore{m: map[string]string{}, fail: true}
	v := NewVault(0)
	v.SetStore(st, nil)
	b := v.Bucket("k")
	b.Put("{{PHONE_aaaaaaaa}}", "13800138000")
	st.mu.Lock()
	st.fail = false
	st.mu.Unlock()
	b.Put("{{PHONE_aaaaaaaa}}", "13800138000")
	if got, ok, _ := st.Get(b.id, "{{PHONE_aaaaaaaa}}"); !ok || got != "13800138000" {
		t.Fatalf("failed write not retried: %q %v", got, ok)
	}
}

func errorsAs(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
