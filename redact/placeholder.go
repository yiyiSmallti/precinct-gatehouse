// Package redact is the part of Gatehouse's redaction other programs may
// use: the built-in rule pack (package rules) and the placeholder format.
// Alcove masks organization session transcripts on the device with it
// (Charter ADR 0013), so the device and Gatehouse never drift apart. It is
// its own module and uses only the standard library.
package redact

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"regexp"
	"strings"

	"github.com/yiyiSmallti/precinct-gatehouse/redact/rules"
)

// RulesVersion names the rule pack as shipped; it changes whenever a
// pattern or validator in package rules changes, so a masked record can say
// which rules masked it.
const RulesVersion = "gatehouse-rules/1"

var b32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Placeholder returns {{KIND_hash8}} for a value. KIND is the kind as
// PlaceholderKind writes it; the hash covers the kind as given and the value
// as rules.Normalize folds it, keyed by key, so the same value under the
// same key always gets the same placeholder.
func Placeholder(key []byte, kind, value string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(kind + "\x00" + rules.Normalize(kind, value)))
	return "{{" + PlaceholderKind(kind) + "_" + b32.EncodeToString(m.Sum(nil))[:8] + "}}"
}

var placeholderKindRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*$`)

// PlaceholderKind writes a kind the way Gatehouse reads placeholders back:
// upper-case ASCII letters and digits in words joined by single
// underscores, starting with a letter. Built-in kinds are already so; a
// detector plugin's kind ("person", "Person", "ADDR2", "人名") is
// upper-cased, other characters become word breaks, and a kind with no
// ASCII letter or digit is written PII. Kinds written alike still get
// different hashes.
func PlaceholderKind(kind string) string {
	if placeholderKindRe.MatchString(kind) {
		return kind
	}
	var b strings.Builder
	brk := false
	for _, r := range kind {
		if r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			if brk && b.Len() > 0 {
				b.WriteByte('_')
			}
			brk = false
			b.WriteRune(r)
			continue
		}
		brk = true
	}
	k := b.String()
	switch {
	case k == "":
		return "PII"
	case k[0] >= '0' && k[0] <= '9':
		return "K" + k
	}
	return k
}
