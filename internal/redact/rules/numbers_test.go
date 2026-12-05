package rules

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// 数字补充扫描（numbers.go）的属性测试：
//   - 用全角/阿拉伯-印度数字、NBSP/全角空格/零宽字符/点/Unicode 连字符改写的手机号、身份证、
//     银行卡（两侧是中文或空格），都被检出为原类别，且区间恰好覆盖改写后的值；
//   - 与相邻数字粘连的银行卡（前接“4 位数字+空格”、后接“空格+1~3 位数字”）仍被检出；
//   - 任意混合文本上 Detect 的结果区间合法、有序、互不重叠（INV-S3）。
func TestNumbersVariantsDetected(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	digitSets := []rune{'0', '０', '٠', '०'} // ASCII、全角、阿拉伯-印度、天城文
	seps := []string{" ", " ", "　", "​", ".", "-", "‐", "－"}
	write := func(v string, groups []int) string {
		zero := digitSets[r.Intn(len(digitSets))]
		sep := seps[r.Intn(len(seps))]
		var b strings.Builder
		pos := 0
		for gi, g := range groups {
			if gi > 0 {
				b.WriteString(sep)
			}
			for _, c := range v[pos : pos+g] {
				if c >= '0' && c <= '9' {
					b.WriteRune(zero + (c - '0'))
				} else {
					b.WriteRune(c)
				}
			}
			pos += g
		}
		return b.String()
	}
	cases := []struct {
		kind   string
		v      string
		groups [][]int
	}{
		{Phone, "13800138000", [][]int{{11}, {3, 4, 4}}},
		{Phone, "15912345678", [][]int{{11}, {3, 4, 4}}},
		{BankCard, "6214830212345671", [][]int{{16}, {4, 4, 4, 4}}},
		{IDCard, "11010519491231002X", [][]int{{18}}},
	}
	for it := 0; it < 3000; it++ {
		c := cases[r.Intn(len(cases))]
		val := write(c.v, c.groups[r.Intn(len(c.groups))])
		pre := []string{"电话 ", "号码：", "卡号 ", "联系"}[r.Intn(4)]
		post := []string{" 谢谢", "。", "，到期", ""}[r.Intn(4)]
		text := pre + val + post
		fs := New(nil).Detect(text)
		found := false
		for _, f := range fs {
			if f.Kind == c.kind && f.Start == len(pre) && f.End == len(pre)+len(val) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s %q not detected as a whole in %q: %+v", c.kind, val, text, fs)
		}
	}
	d := New(nil)
	for _, s := range []string{
		"卡号 6214830212345671 12月到期", "账户 0001 6214830212345671", "0001 6214 8302 1234 5671 99",
		"卡号 ６２１４８３０２１２３４５６７１ 1２月",
	} {
		if !hasKindRules(d.Detect(s), BankCard) {
			t.Errorf("bank card not detected in %q", s)
		}
	}
}

func hasKindRules(fs []Finding, k string) bool {
	for _, f := range fs {
		if f.Kind == k {
			return true
		}
	}
	return false
}

func TestNumbersSpansWellFormed(t *testing.T) {
	r := rand.New(rand.NewSource(9))
	frags := append([]string{"１３８", "００１３", "８０００", " ", "​", "　", ".", "‐", "x", "X", "٠١٢", "6214830212345671", "12月"}, scopeFrags...)
	d := New(nil)
	for it := 0; it < 20000; it++ {
		var b strings.Builder
		for i := r.Intn(16); i >= 0; i-- {
			b.WriteString(frags[r.Intn(len(frags))])
		}
		s := b.String()
		fs := d.Detect(s)
		for i, f := range fs {
			if f.Start < 0 || f.End > len(s) || f.Start >= f.End {
				t.Fatalf("bad span %+v in %q", f, s)
			}
			if utf8.ValidString(s) && (!utf8.ValidString(s[:f.Start]) || !utf8.ValidString(s[f.Start:f.End])) {
				t.Fatalf("span %+v cuts a character in %q", f, s)
			}
			if i > 0 && f.Start < fs[i-1].End {
				t.Fatalf("unsorted or overlapping %+v in %q", fs, s)
			}
		}
	}
}
