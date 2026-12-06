package redact

import "testing"

// TestDetectCacheKeyNoDelimiterCollision: the detector part of the key
// contains NUL itself, so a NUL separator alone made different
// (source, text) pairs hash the same bytes.
func TestDetectCacheKeyNoDelimiterCollision(t *testing.T) {
	c := NewDetectCache(16)
	k1 := c.key("a\x00b", "c")
	k2 := c.key("a", "b\x00c")
	if k1 == k2 {
		t.Fatalf("DetectCache.key collided on NUL-separated boundary inputs")
	}
	if c.key("src", "hello") != c.key("src", "hello") {
		t.Fatalf("DetectCache.key must be deterministic for identical inputs")
	}
}
