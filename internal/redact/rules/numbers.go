package rules

import (
	"regexp"
	"strings"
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

// foldNumbers returns text with Unicode digits as ASCII, Unicode spaces as
// ' ', dashes as '-', a dot between two digits as ' ', and zero-width
// characters removed. Byte i of the result comes from text[start[i]:end[i]].
// ok is false when nothing was folded.
func foldNumbers(text string) (folded string, start, end []int, ok bool) {
	need := false
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf || text[i] == '.' && i > 0 && isDigit(text[i-1]) {
			need = true
			break
		}
	}
	if !need {
		return "", nil, nil, false
	}
	var b strings.Builder
	b.Grow(len(text))
	start = make([]int, 0, len(text))
	end = make([]int, 0, len(text))
	emit := func(c byte, s, e int) {
		b.WriteByte(c)
		start = append(start, s)
		end = append(end, e)
	}
	digitAt := func(i int) bool {
		r, _ := utf8.DecodeRuneInString(text[i:])
		_, d := FoldDigit(r)
		return d
	}
	changed := false
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		var c byte
		switch d, isD := FoldDigit(r); {
		case isD:
			c = byte(d)
		case zeroWidth(r):
			changed = true
			i += n
			continue
		case r == '.' || r == '\uff0e':
			c = byte(r)
			if r == '\uff0e' {
				c = '.'
			}
			if b.Len() > 0 && isDigit(b.String()[b.Len()-1]) && i+n < len(text) && digitAt(i+n) {
				c = ' '
			}
		case r != ' ' && unicode.IsSpace(r):
			c = ' '
		case r != '-' && numberDash(r):
			c = '-'
		default:
			// copied as is, byte by byte
			for k := 0; k < n; k++ {
				emit(text[i+k], i, i+n)
			}
			i += n
			continue
		}
		if n != 1 || c != text[i] {
			changed = true
		}
		emit(c, i, i+n)
		i += n
	}
	if !changed {
		return "", nil, nil, false
	}
	return b.String(), start, end, true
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
// their findings added.
func detectNumbers(text string, out []Finding) []Finding {
	taken := func(s, e int) bool {
		for _, f := range out {
			if s < f.End && e > f.Start {
				return true
			}
		}
		return false
	}
	// add records a match at [s, e) of view (text, or its folded form with
	// the offset maps st/en).
	add := func(p pattern, view string, st, en []int, s, e int) bool {
		if p.edge != nil && !p.edge(view, s, e) {
			return false
		}
		if p.check != nil && !p.check(view[s:e]) {
			return false
		}
		os, oe := s, e
		if st != nil {
			os, oe = st[s], en[e-1]
		}
		if p.ctx && orderCtx.MatchString(text[max(0, os-40):os]) {
			return false
		}
		if taken(os, oe) {
			return false
		}
		out = append(out, Finding{Kind: p.kind, Start: os, End: oe})
		return true
	}
	bank := func(view string, st, en []int) {
		bankWindows(view, func(s, e int) bool {
			return bankWhole.MatchString(view[s:e]) && add(bankPat, view, st, en, s, e)
		})
	}
	bank(text, nil, nil)
	if f, st, en, ok := foldNumbers(text); ok {
		for _, p := range foldedPats {
			for _, m := range p.re.FindAllStringIndex(f, -1) {
				add(p, f, st, en, m[0], m[1])
			}
		}
		bank(f, st, en)
	}
	return out
}
