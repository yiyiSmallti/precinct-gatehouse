package rules

import (
	"regexp"
	"unicode"
	"unicode/utf8"
)

// The number patterns (ID card, phone, bank card) take ASCII digits with
// ASCII space or hyphen separators, and each runs as one greedy regexp. Two
// passes after them find what that misses:
//
//   - numbers written with digits of another script (full-width １３８…),
//     Unicode spaces (NBSP from web pages and documents, U+3000), Unicode
//     dashes, zero-width characters or dots between the digit groups: the
//     text is folded to the ASCII form and the patterns run on that;
//   - bank cards whose greedy match took a neighbouring number ("6214… 12月",
//     "0001 6214…") and then failed the Luhn check: every window of whole
//     digit groups shaped like a card is tried.
//
// Both passes only add findings that overlap none already found, and run on
// the whole text, so the scopes of scan.go do not apply to them.

// FoldDigit returns the ASCII digit for a decimal digit of any script.
func FoldDigit(r rune) (rune, bool) {
	if r >= '0' && r <= '9' {
		return r, true
	}
	if r < utf8.RuneSelf || !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	// every Nd range is made of whole 0-9 sequences
	for _, rg := range unicode.Nd.R16 {
		if r >= rune(rg.Lo) && r <= rune(rg.Hi) {
			return '0' + (r-rune(rg.Lo))%10, true
		}
	}
	for _, rg := range unicode.Nd.R32 {
		if r >= rune(rg.Lo) && r <= rune(rg.Hi) {
			return '0' + (r-rune(rg.Lo))%10, true
		}
	}
	return 0, false
}

// zeroWidth reports characters that render as nothing.
func zeroWidth(r rune) bool {
	switch r {
	case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\u00ad':
		return true
	}
	return false
}

// numberDash reports dashes people put between digit groups.
func numberDash(r rune) bool {
	return r == '-' || r >= '\u2010' && r <= '\u2015' || r == '\u2212' || r == '\ufe63' || r == '\uff0d'
}

// numberSeparator reports the characters Normalize drops from a phone or
// bank card number.
func numberSeparator(r rune) bool {
	switch r {
	case '+', '(', ')', '.', '\uff0b', '\uff08', '\uff09', '\uff0e':
		return true
	}
	return unicode.IsSpace(r) || zeroWidth(r) || numberDash(r)
}

// numberRune reports whether r can be part of a number the number patterns
// look for, in ASCII or once folded; afterDigit allows the X of an ID card.
func numberRune(r rune, afterDigit bool) bool {
	if r < utf8.RuneSelf {
		return isDigit(byte(r)) || r == ' ' || r == '-' || r == '+' || r == '.' || afterDigit && (r == 'X' || r == 'x')
	}
	_, d := FoldDigit(r)
	return d || zeroWidth(r) || numberDash(r) || unicode.IsSpace(r) || r == '\uff0e'
}

// numberSpan is a maximal run of numberRune characters in text.
type numberSpan struct {
	start, end int
	digits     int  // decimal digits in any script
	fold       bool // holds a character the ASCII patterns do not take
}

// numberSpans returns the runs that hold at least min digits.
func numberSpans(text string, min int) []numberSpan {
	var out []numberSpan
	cur := numberSpan{start: -1}
	prevDigit := false
	flush := func(end int) {
		if cur.start >= 0 && cur.digits >= min {
			cur.end = end
			out = append(out, cur)
		}
		cur = numberSpan{start: -1}
	}
	for i := 0; i < len(text); {
		r, n := rune(text[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRuneInString(text[i:])
		}
		if !numberRune(r, prevDigit) {
			flush(i)
			prevDigit = false
			i += n
			continue
		}
		if cur.start < 0 {
			cur.start = i
		}
		_, d := FoldDigit(r)
		if d {
			cur.digits++
		}
		if r >= utf8.RuneSelf || r == '.' && prevDigit {
			cur.fold = true
		}
		prevDigit = d
		i += n
	}
	flush(len(text))
	return out
}

// numberView is the text of a span plus the character on each side (so the
// patterns' boundary checks see the real neighbours), folded when the span
// needs it: Unicode digits as ASCII, Unicode spaces as ' ', dashes as '-', a
// dot between two digits as ' ', zero-width characters removed. Byte i of s
// comes from text[start[i]:end[i]].
type numberView struct {
	s          string
	start, end []int
}

func newNumberView(text string, sp numberSpan) numberView {
	lo, hi := sp.start, sp.end
	if lo > 0 {
		_, n := utf8.DecodeLastRuneInString(text[:lo])
		lo -= n
	}
	if hi < len(text) {
		_, n := utf8.DecodeRuneInString(text[hi:])
		hi += n
	}
	var b []byte
	var start, end []int
	emit := func(c byte, s, e int) {
		b = append(b, c)
		start = append(start, s)
		end = append(end, e)
	}
	digitAt := func(i int) bool {
		if i >= hi {
			return false
		}
		r, _ := utf8.DecodeRuneInString(text[i:])
		_, d := FoldDigit(r)
		return d
	}
	for i := lo; i < hi; {
		r, n := utf8.DecodeRuneInString(text[i:])
		inner := i >= sp.start && i < sp.end
		var c byte
		d, isD := FoldDigit(r)
		switch {
		case !inner || !sp.fold:
			for k := 0; k < n; k++ {
				emit(text[i+k], i, i+n)
			}
			i += n
			continue
		case isD:
			c = byte(d)
		case zeroWidth(r):
			i += n
			continue
		case r == '.' || r == '\uff0e':
			c = '.'
			if len(b) > 0 && isDigit(b[len(b)-1]) && digitAt(i+n) {
				c = ' '
			}
		case r != ' ' && unicode.IsSpace(r):
			c = ' '
		case r != '-' && numberDash(r):
			c = '-'
		default:
			c = byte(r) // ASCII
		}
		emit(c, i, i+n)
		i += n
	}
	return numberView{s: string(b), start: start, end: end}
}

var (
	bankWhole = regexp.MustCompile(`^(?:\d{4}(?:[ -]?\d{4}){2,3}(?:[ -]?\d{1,3})?|\d{13,19})$`)
	bankPat   = func() pattern {
		for _, p := range patterns {
			if p.kind == BankCard {
				return p
			}
		}
		panic("rules: no bank card pattern")
	}()
	foldedPats = func() []pattern {
		var out []pattern
		for _, p := range patterns {
			if p.kind == IDCard || p.kind == Phone || p.kind == BankCard {
				out = append(out, p)
			}
		}
		return out
	}()
)

// bankWindows calls try on each window of whole digit groups of s (groups
// joined by one space or hyphen) that has 13 to 19 digits, longest first
// from each group; after a window is accepted the next starts after it.
func bankWindows(s string, try func(st, en int) bool) {
	for i := 0; i < len(s); {
		if !isDigit(s[i]) {
			i++
			continue
		}
		var g [][2]int
		j := i
		for {
			k := j
			for k < len(s) && isDigit(s[k]) {
				k++
			}
			g = append(g, [2]int{j, k})
			if k+1 < len(s) && (s[k] == ' ' || s[k] == '-') && isDigit(s[k+1]) {
				j = k + 1
				continue
			}
			j = k
			break
		}
		for a := 0; a < len(g); a++ {
			digits := 0
			for b := a; b < len(g) && b <= a+4; b++ {
				digits += g[b][1] - g[b][0]
			}
			for b := min(len(g)-1, a+4); b >= a; b-- {
				if digits >= 13 && digits <= 19 && try(g[a][0], g[b][1]) {
					a = b
					break
				}
				digits -= g[b][1] - g[b][0]
			}
		}
		i = j
	}
}

// detectNumbers runs the two passes described above and returns out with
// their findings added. Both work on the runs of number characters only.
func detectNumbers(text string, out []Finding) []Finding {
	taken := func(s, e int) bool {
		for _, f := range out {
			if s < f.End && e > f.Start {
				return true
			}
		}
		return false
	}
	// add records a match at [s, e) of the view.
	add := func(p pattern, v numberView, s, e int) bool {
		if p.edge != nil && !p.edge(v.s, s, e) {
			return false
		}
		if p.check != nil && !p.check(v.s[s:e]) {
			return false
		}
		os, oe := v.start[s], v.end[e-1]
		if p.ctx && orderCtx.MatchString(text[max(0, os-40):os]) {
			return false
		}
		if taken(os, oe) {
			return false
		}
		out = append(out, Finding{Kind: p.kind, Start: os, End: oe})
		return true
	}
	// a phone number has 11 digits, ID cards and bank cards more
	for _, sp := range numberSpans(text, 11) {
		v := newNumberView(text, sp)
		if sp.fold {
			for _, p := range foldedPats {
				for _, m := range p.re.FindAllStringIndex(v.s, -1) {
					add(p, v, m[0], m[1])
				}
			}
		}
		bankWindows(v.s, func(s, e int) bool {
			return bankWhole.MatchString(v.s[s:e]) && add(bankPat, v, s, e)
		})
	}
	return out
}
