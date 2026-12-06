package redact

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
)

// DefaultDetectCacheEntries bounds the detector result cache.
const DefaultDetectCacheEntries = 65536

// DetectCache remembers what each detector plugin found in a text, so the
// history of a multi-turn conversation, sent again with every turn, is not
// scanned again: a model-based detector takes seconds per long message.
//
// Entries are keyed by a salted hash of (detector, text) and hold only
// kinds, offsets and scores, never text. Raw plugin results are stored:
// min_confidence, never_mask and actions apply after a lookup, so a reload of
// those settings needs no invalidation. Failed calls are not cached. The cache
// is per process and shared by the configuration snapshots built on reload.
//
// The detector part of the key is its name and its CacheID (see
// CacheIdentity): a plugin kept running across a reload keeps its results,
// one started anew (new path, arguments or binary) is called again. A
// detector without a CacheID is told apart by its value, so a replaced one
// never answers with its predecessor's results.
type DetectCache struct {
	salt [16]byte
	max  int

	mu sync.Mutex
	ll *list.List // front = most recently used
	m  map[[32]byte]*list.Element

	idMu sync.Mutex
	ids  map[ExternalDetector]uint64 // detectors without a CacheID
	next uint64

	hits, misses atomic.Uint64
}

// CacheIdentity is implemented by a detector whose results may be shared
// with other values that return the same CacheID: the same running plugin
// behind a new wrapper after a reload. A detector that changes (restarted
// process, new binary or arguments) must return a new CacheID.
type CacheIdentity interface {
	CacheID() string
}

// source returns the detector part of the cache key, or false when d
// cannot be identified (its results are then not cached).
func (c *DetectCache) source(d ExternalDetector) (string, bool) {
	if ci, ok := d.(CacheIdentity); ok {
		return d.Name() + "\x00" + ci.CacheID(), true
	}
	if t := reflect.TypeOf(d); t == nil || !t.Comparable() {
		return "", false
	}
	c.idMu.Lock()
	defer c.idMu.Unlock()
	if c.ids == nil {
		c.ids = map[ExternalDetector]uint64{}
	}
	id, ok := c.ids[d]
	if !ok {
		c.next++
		id = c.next
		c.ids[d] = id
	}
	return d.Name() + "\x00#" + strconv.FormatUint(id, 10), true
}

type cacheEntry struct {
	key [32]byte
	fs  []Finding
}

// NewDetectCache creates a cache holding up to max texts' results.
func NewDetectCache(max int) *DetectCache {
	c := &DetectCache{max: max, ll: list.New(), m: map[[32]byte]*list.Element{}}
	_, _ = rand.Read(c.salt[:])
	return c
}

// key length-prefixes both parts: source itself contains NUL (see source) and
// text may too, so a NUL separator alone would let two different
// (source, text) pairs hash the same bytes and share results.
func (c *DetectCache) key(source, text string) [32]byte {
	h := sha256.New()
	h.Write(c.salt[:])
	var lenBuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lenBuf[:], uint64(len(source)))
	h.Write(lenBuf[:n])
	h.Write([]byte(source))
	n = binary.PutUvarint(lenBuf[:], uint64(len(text)))
	h.Write(lenBuf[:n])
	h.Write([]byte(text))
	var k [32]byte
	h.Sum(k[:0])
	return k
}

func (c *DetectCache) get(k [32]byte) ([]Finding, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[k]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	c.hits.Add(1)
	c.ll.MoveToFront(el)
	return el.Value.(*cacheEntry).fs, true
}

func (c *DetectCache) put(k [32]byte, fs []Finding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		el.Value.(*cacheEntry).fs = fs
		c.ll.MoveToFront(el)
		return
	}
	c.m[k] = c.ll.PushFront(&cacheEntry{key: k, fs: fs})
	for c.ll.Len() > c.max {
		el := c.ll.Back()
		c.ll.Remove(el)
		delete(c.m, el.Value.(*cacheEntry).key)
	}
}

// Stats reports cache hits, misses and the number of cached texts.
func (c *DetectCache) Stats() (hits, misses uint64, entries int) {
	c.mu.Lock()
	entries = c.ll.Len()
	c.mu.Unlock()
	return c.hits.Load(), c.misses.Load(), entries
}
