package astrlink

import (
	"encoding/binary"
	"math/rand"
	"testing"
	"testing/quick"
)

// Property test for the tokenizer; ids refer to docs/property-tests.md in
// the gateway repository. testing/quick keeps this module's go.mod unchanged.

// propCharsmap builds a SentencePiece precompiled charsmap (darts-clone
// double array) with single-byte keys: \x01 is deleted (as real charsmaps
// delete control characters), \x02 expands to "AB" and 'A' becomes 'a'.
func propCharsmap(t *testing.T) *precompiled {
	t.Helper()
	normalized := []byte("\x00AB\x00a\x00")
	repl := map[byte]uint32{0x01: 0, 0x02: 1, 'A': 4}
	const root, leaves = 256, 512
	array := make([]uint32, 1024)
	array[0] = root << 10
	for c, v := range repl {
		node := root ^ uint32(c)
		leaf := leaves + uint32(c)
		array[node] = uint32(c) | 1<<8 | (node^leaf)<<10
		array[leaf] = v
	}
	b := make([]byte, 4+4*len(array))
	binary.LittleEndian.PutUint32(b, uint32(4*len(array)))
	for i, u := range array {
		binary.LittleEndian.PutUint32(b[4+4*i:], u)
	}
	p, err := newPrecompiled(append(b, normalized...))
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"\x01": "", "\x02": "AB", "A": "a"} {
		if got, ok := p.transform(k); !ok || got != want {
			t.Fatalf("charsmap fixture: transform(%q) = %q,%v, want %q", k, got, ok, want)
		}
	}
	if _, ok := p.transform("x"); ok {
		t.Fatal("charsmap fixture maps x")
	}
	return p
}

// TestProp_NormalizeKeepsOriginalOffsets: whatever runs of characters the
// charsmap deletes (at the start, in the middle, at the end), expands or
// rewrites, every character it keeps is aligned to exactly its own original
// code point, and every alignment stays inside the text, so the gateway masks
// the right characters (c8ea7ea "keep offsets of leading deleted characters":
// "\x01\x01\x01... Emily Carter" left "ter" unmasked).
func TestProp_NormalizeKeepsOriginalOffsets(t *testing.T) {
	p := propCharsmap(t)
	alphabet := []rune{'\x01', '\x01', '\x02', 'A', 'x', 'y', ' ', 'é', '中', '😀'}
	kept := map[rune]bool{'x': true, 'y': true, ' ': true, 'é': true, '中': true, '😀': true}
	prop := func(codes []uint8, lead uint8, baseSeed uint16) bool {
		var in []rune
		for i := 0; i < int(lead%5); i++ {
			in = append(in, '\x01')
		}
		for _, c := range codes {
			in = append(in, alphabet[int(c)%len(alphabet)])
		}
		base := int(baseSeed % 1000)
		out, al := p.normalize(in, base)
		if len(out) != len(al) {
			t.Logf("%q: %d runes, %d alignments", string(in), len(out), len(al))
			return false
		}
		// the kept characters, in order, with their original indexes
		var origIdx []int
		for i, r := range in {
			if kept[r] {
				origIdx = append(origIdx, i)
			}
		}
		k := 0
		for j, r := range out {
			if al[j].s < base || al[j].e > base+len(in) || al[j].s > al[j].e {
				t.Logf("%q base %d: rune %d %q aligned to [%d,%d), outside the text", string(in), base, j, r, al[j].s, al[j].e)
				return false
			}
			if !kept[r] {
				continue
			}
			i := origIdx[k]
			k++
			if r != in[i] || al[j].s != base+i || al[j].e != base+i+1 {
				t.Logf("%q base %d: output rune %d %q aligned to [%d,%d), want [%d,%d)", string(in), base, j, r, al[j].s, al[j].e, base+i, base+i+1)
				return false
			}
		}
		if k != len(origIdx) {
			t.Logf("%q: %d kept characters in output, want %d", string(in), k, len(origIdx))
			return false
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 2000, Rand: rand.New(rand.NewSource(20261205))}); err != nil {
		t.Fatal(err)
	}
}
