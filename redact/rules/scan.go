package rules

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Running every pattern over the whole text made redaction cost about
// 0.25 ms per KB, which on a long agent history (hundreds of KB of code and
// logs) added hundreds of milliseconds per request. A scope narrows each
// pattern to the parts of the text it could match, found with literal scans,
// so that the regexps only run where needed. A scope must never drop a
// match: it returns the whole text when it cannot decide.

// scope is where a pattern runs: the whole text, a list of disjoint spans
// (the pattern's unanchored regexp runs inside each), or a list of match
// starts (the anchored regexp runs at each).
type scope struct {
	whole  bool
	spans  [][2]int
	starts []int
}

type scopeFunc func(t *scanText) scope

var wholeText = scope{whole: true}

// scanText is the text being scanned plus lazily computed helpers.
type scanText struct {
	s       string
	lowerOK bool
	lower   string
	done    bool
	digits  [][2]int // digitRuns, shared by the number patterns
}

func newScanText(s string) *scanText { return &scanText{s: s} }

// lowerText returns the lower-cased text when its byte offsets match the
// original and (?i) matching cannot reach a letter through a non-ASCII fold
// (U+017F ſ folds to s, U+212A K to k); ok is false otherwise.
func (t *scanText) lowerText() (string, bool) {
	if !t.done {
		t.done = true
		if !strings.ContainsRune(t.s, '\u017f') && !strings.ContainsRune(t.s, '\u212a') {
			t.lower, t.lowerOK = LowerSameOffsets(t.s)
		}
	}
	return t.lower, t.lowerOK
}

// LowerSameOffsets lower-cases s and reports whether every byte offset of
// the result matches s, that is whether each character kept its encoded
// width (İ lowers to the one-byte i, Ⱥ to the three-byte ⱥ: equal total
// lengths do not imply equal offsets). Invalid UTF-8 bytes are copied as is.
func LowerSameOffsets(s string) (string, bool) {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(s), true
	}
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			b = append(b, c)
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 {
			b = append(b, s[i])
			i++
			continue
		}
		l := unicode.ToLower(r)
		if utf8.RuneLen(l) != n {
			return "", false
		}
		b = utf8.AppendRune(b, l)
		i += n
	}
	return string(b), true
}

// run reports every match of p within its scope, exactly as
// p.re.FindAllStringSubmatchIndex over the whole text would.
func (t *scanText) run(p pattern, record func(pattern, []int)) {
	sc := wholeText
	if p.scope != nil {
		sc = p.scope(t)
	}
	shift := func(m []int, off int) []int {
		for i := range m {
			if m[i] >= 0 {
				m[i] += off
			}
		}
		return m
	}
	switch {
	case sc.whole:
		for _, m := range p.re.FindAllStringSubmatchIndex(t.s, -1) {
			record(p, m)
		}
	case sc.spans != nil:
		for _, sp := range sc.spans {
			for _, m := range p.re.FindAllStringSubmatchIndex(t.s[sp[0]:sp[1]], -1) {
				record(p, shift(m, sp[0]))
			}
		}
	default:
		last := 0
		for _, st := range sc.starts {
			if st < last {
				continue // inside the previous match, as FindAll skips it
			}
			m := p.anchored.FindStringSubmatchIndex(t.s[st:])
			if m == nil {
				continue
			}
			m = shift(m, st)
			record(p, m)
			last = max(m[1], st+1)
		}
	}
}

// anchoredPattern sets p.re and its anchored form from expr.
func anchoredPattern(p pattern, expr string) pattern {
	p.re = regexp.MustCompile(expr)
	p.anchored = regexp.MustCompile(`^(?:` + expr + `)`)
	return p
}

// ifContains runs the pattern on the whole text when it contains any of lits.
func ifContains(lits ...string) scopeFunc {
	return func(t *scanText) scope {
		for _, l := range lits {
			if strings.Contains(t.s, l) {
				return wholeText
			}
		}
		return scope{spans: [][2]int{}}
	}
}

// ifContainsAll runs the pattern on the whole text when it contains all lits.
func ifContainsAll(lits ...string) scopeFunc {
	return func(t *scanText) scope {
		for _, l := range lits {
			if !strings.Contains(t.s, l) {
				return scope{spans: [][2]int{}}
			}
		}
		return wholeText
	}
}

// wordStarts scopes a pattern of the form \b(?:lit1...|lit2...|...) to
// where one of lits occurs after a non-word byte. Every lit must start with
// an ASCII word character, so \b holds at such a match start exactly when
// the byte before it is not one; the anchored regexp then runs there, where
// its own leading \b always holds. fold searches the lower-cased text for
// lower-case lits, for a (?i) pattern, and falls back to the whole text when
// lower-casing would shift offsets or a non-ASCII letter folds to ASCII.
func wordStarts(fold bool, lits ...string) scopeFunc {
	return func(t *scanText) scope {
		s := t.s
		if fold {
			lower, ok := t.lowerText()
			if !ok {
				return wholeText
			}
			s = lower
		}
		var starts []int
		for _, l := range lits {
			for off := 0; ; {
				i := strings.Index(s[off:], l)
				if i < 0 {
					break
				}
				at := off + i
				if at == 0 || !isWordByte(s[at-1]) {
					starts = append(starts, at)
				}
				off = at + 1
			}
		}
		if len(starts) == 0 {
			return scope{spans: [][2]int{}}
		}
		sort.Ints(starts)
		return scope{starts: slices.Compact(starts)}
	}
}

// byteSet is a set of bytes, for the run scans below.
type byteSet [256]bool

func newByteSet(in func(c byte) bool) *byteSet {
	var s byteSet
	for c := 0; c < 256; c++ {
		s[c] = in(byte(c))
	}
	return &s
}

// runs returns the maximal runs of bytes accepted by in that satisfy keep.
// Every match of a pattern whose characters are all accepted by in lies
// inside one run; when in accepts every \w byte, \b at a run's edges means
// the same as in the whole text.
func runs(s string, in *byteSet, keep func(i, j int) bool) [][2]int {
	out := [][2]int{}
	for i := 0; i < len(s); {
		if !in[s[i]] {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && in[s[j]] {
			j++
		}
		if keep(i, j) {
			out = append(out, [2]int{i, j})
		}
		i = j
	}
	return out
}

// runsAround returns, in order and without repeats, the maximal runs of
// bytes accepted by in that contain one of the given [start, end) spans:
// runs(s, in, keep) where keep is "holds one of the spans", for spans found
// by a literal search. at must be sorted by start.
func runsAround(s string, in *byteSet, at [][2]int) [][2]int {
	out := [][2]int{}
	for _, sp := range at {
		k, end := sp[0], sp[1]
		if n := len(out); n > 0 && k < out[n-1][1] {
			continue // inside the run already found
		}
		if k >= len(s) || !in[s[k]] {
			continue
		}
		i := k
		for i > 0 && in[s[i-1]] {
			i--
		}
		j := k + 1
		for j < len(s) && in[s[j]] {
			j++
		}
		if end <= j {
			out = append(out, [2]int{i, j})
		}
	}
	return out
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isWordByte(c byte) bool {
	return isDigit(c) || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

var (
	digitRunBytes  = newByteSet(func(c byte) bool { return isWordByte(c) || c == '+' || c == '-' || c == ' ' })
	emailRunBytes  = newByteSet(func(c byte) bool { return isWordByte(c) || strings.IndexByte(".%+-@", c) >= 0 })
	ipRunBytes     = newByteSet(func(c byte) bool { return isWordByte(c) || c == '.' })
	domainRunBytes = newByteSet(func(c byte) bool { return isWordByte(c) || c == '.' || c == '-' })
)

// digitRuns scopes the number patterns (ID card, USCC, phone, bank card),
// whose characters are ASCII letters, digits, '+', '-' and ' ', and which
// all need at least six digits.
func digitRuns(t *scanText) scope {
	if t.digits == nil {
		t.digits = runs(t.s, digitRunBytes,
			func(i, j int) bool {
				n := 0
				for ; i < j; i++ {
					if isDigit(t.s[i]) {
						if n++; n >= 6 {
							return true
						}
					}
				}
				return false
			})
	}
	return scope{spans: t.digits}
}

// emailRuns scopes e-mail addresses to runs of address characters with '@'.
func emailRuns(t *scanText) scope {
	var at [][2]int
	for off := 0; ; {
		i := strings.IndexByte(t.s[off:], '@')
		if i < 0 {
			break
		}
		at = append(at, [2]int{off + i, off + i + 1})
		off += i + 1
	}
	if at == nil {
		return scope{spans: [][2]int{}}
	}
	return scope{spans: runsAround(t.s, emailRunBytes, at)}
}

// ipRuns scopes private IPv4 addresses to runs of word bytes and dots that
// hold at least three dots.
func ipRuns(t *scanText) scope {
	return scope{spans: runs(t.s, ipRunBytes,
		func(i, j int) bool { return strings.Count(t.s[i:j], ".") >= 3 })}
}

// domainRuns scopes internal host names to runs of host characters that
// contain one of the suffixes. Non-ASCII suffixes or (?i) folds through
// non-ASCII letters fall back to the whole text.
func domainRuns(suffix []string) scopeFunc {
	return func(t *scanText) scope {
		for _, sfx := range suffix {
			if !isASCII(sfx) {
				return wholeText
			}
		}
		lower, ok := t.lowerText()
		if !ok {
			return wholeText
		}
		// every suffix starts with '.', so a run holding one has a dot
		var at [][2]int
		for _, sfx := range suffix {
			if sfx == "" {
				continue
			}
			for off := 0; ; {
				i := strings.Index(lower[off:], sfx)
				if i < 0 {
					break
				}
				at = append(at, [2]int{off + i, off + i + len(sfx)})
				off += i + 1
			}
		}
		if at == nil {
			return scope{spans: [][2]int{}}
		}
		sort.Slice(at, func(i, j int) bool { return at[i][0] < at[j][0] })
		return scope{spans: runsAround(t.s, domainRunBytes, at)}
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// kvTriggers start every keyword of the key/value secret pattern.
var kvTriggers = []string{"pass", "pwd", "secret", "api", "access", "private", "auth", "client", "密码", "口令", "密钥"}

// kvStarts returns where a key/value secret keyword starts.
func kvStarts(t *scanText) scope {
	lower, ok := t.lowerText()
	if !ok {
		return wholeText
	}
	var starts []int
	for _, k := range kvTriggers {
		for off := 0; ; {
			i := strings.Index(lower[off:], k)
			if i < 0 {
				break
			}
			starts = append(starts, off+i)
			off += i + len(k)
		}
	}
	sort.Ints(starts)
	return scope{starts: starts}
}

var plateProvinces = func() map[rune]bool {
	m := map[rune]bool{}
	for _, r := range "京津沪渝冀豫云辽黑湘皖鲁新苏浙赣鄂桂甘晋蒙陕吉闽贵粤青藏川宁琼" {
		m[r] = true
	}
	return m
}()

// plateStarts returns where a province character is followed by an
// upper-case letter, as every licence plate starts.
func plateStarts(t *scanText) scope {
	starts := []int{}
	s := t.s
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if i+n < len(s) && s[i+n] >= 'A' && s[i+n] <= 'Z' && plateProvinces[r] {
			starts = append(starts, i)
		}
		i += n
	}
	return scope{starts: starts}
}
