package tiered

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
)

const (
	maxStarterBodyBytes = 512 * 1024 // 512 KiB cap per starter template
	starterLCPMinBytes  = 2048       // minimum shared static prefix bytes to accept LCP shrink
	starterHeadSigBytes = 512        // opening bytes used for family grouping
	starterWarmTimeout  = 120 * time.Second
)

// ErrStarterNotFound indicates an unknown starter hash.
var ErrStarterNotFound = errors.New("starter hash not found")

// StarterCacheConfig mirrors config.TieredStarterCache.
type StarterCacheConfig = config.TieredStarterCache

func defaultStarterConfig(defaultPersist string) StarterCacheConfig {
	return StarterCacheConfig{
		Enabled:           true,
		CanonicalizeTools: true,
		MinTokens:         1024,
		MaxTokens:         100000,
		MinHits:           2,
		MaxEntries:        32,
		KeepAliveSec:      240,
		CheckIntervalSec:  30,
		StartupDelaySec:   15,
		EntryTTLHours:     168,
		PersistPath:       defaultPersist,
	}
}

func applyStarterDefaults(c *StarterCacheConfig, defaultPersist string) {
	def := defaultStarterConfig(defaultPersist)
	if c.MinTokens <= 0 {
		c.MinTokens = def.MinTokens
	}
	if c.MaxTokens <= 0 {
		c.MaxTokens = def.MaxTokens
	}
	if c.MinHits <= 0 {
		c.MinHits = def.MinHits
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = def.MaxEntries
	}
	if c.KeepAliveSec <= 0 {
		c.KeepAliveSec = def.KeepAliveSec
	}
	if c.CheckIntervalSec <= 0 {
		c.CheckIntervalSec = def.CheckIntervalSec
	}
	if c.StartupDelaySec <= 0 {
		c.StartupDelaySec = def.StartupDelaySec
	}
	if c.EntryTTLHours <= 0 {
		c.EntryTTLHours = def.EntryTTLHours
	}
	if c.PersistPath == "" {
		c.PersistPath = def.PersistPath
	}
}

// StarterEntry represents one tracked system+tools starter prefix family.
type StarterEntry struct {
	Hash              string                     `json:"hash"`
	OriginTarget      string                     `json:"origin_target,omitempty"`
	Model             string                     `json:"model"`
	ClientHint        string                     `json:"client_hint,omitempty"`
	Label             string                     `json:"label,omitempty"`
	SystemMsgs        []json.RawMessage          `json:"system_msgs,omitempty"`
	Tools             json.RawMessage            `json:"tools,omitempty"`
	ToolsCount        int                        `json:"tools_count"`
	ExtraOpts         map[string]json.RawMessage `json:"extra_opts,omitempty"`
	EstTokens         int                        `json:"est_tokens"`
	Hits              int64                      `json:"hits"`
	Pinned            bool                       `json:"pinned"`
	LCPShrunk         bool                       `json:"lcp_shrunk"`
	FirstSeen         time.Time                  `json:"first_seen"`
	LastSeen          time.Time                  `json:"last_seen"`
	LastUsed          time.Time                  `json:"last_used"`
	LastWarmed        time.Time                  `json:"last_warmed,omitempty"`
	LastWarmTarget    string                     `json:"last_warm_target,omitempty"`
	LastWarmPrompt    int                        `json:"last_warm_prompt,omitempty"`
	LastWarmCached    int                        `json:"last_warm_cached,omitempty"`
	LastWarmMs        int64                      `json:"last_warm_ms,omitempty"`
	LastWarmErr       string                     `json:"last_warm_err,omitempty"`
	NeedsWarm         bool                       `json:"-"`
	LastWarmAttempt   time.Time                  `json:"-"`
	PendingWarmTarget string                     `json:"-"`
}

// StarterView is a redacted view of a StarterEntry for admin APIs (omits full prompt text).
type StarterView struct {
	Hash           string `json:"hash"`
	Label          string `json:"label,omitempty"`
	Model          string `json:"model"`
	ClientHint     string `json:"client_hint,omitempty"`
	ToolsCount     int    `json:"tools_count"`
	EstTokens      int    `json:"est_tokens"`
	Hits           int64  `json:"hits"`
	Pinned         bool   `json:"pinned"`
	Qualified      bool   `json:"qualified"`
	LCPShrunk      bool   `json:"lcp_shrunk"`
	SystemPreview  string `json:"system_preview,omitempty"`
	FirstSeen      string `json:"first_seen"`
	LastSeen       string `json:"last_seen"`
	LastWarmed     string `json:"last_warmed,omitempty"`
	LastWarmTarget string `json:"last_warm_target,omitempty"`
	LastWarmPrompt int    `json:"last_warm_prompt,omitempty"`
	LastWarmCached int    `json:"last_warm_cached,omitempty"`
	LastWarmMs     int64  `json:"last_warm_ms,omitempty"`
	LastWarmErr    string `json:"last_warm_err,omitempty"`
}

type StarterTemplate struct {
	FamilyHash   string
	OriginTarget string
	Model        string
	ClientHint   string
	SystemMsgs   []json.RawMessage
	Tools        json.RawMessage
	ToolsCount   int
	ExtraOpts    map[string]json.RawMessage
	EstTokens    int
}

func normalizeOriginTarget(t string) string {
	if t == "external" {
		return "external"
	}
	return "local"
}

type StarterCache struct {
	router *Router

	saveMu  sync.Mutex
	mu      sync.RWMutex
	cfg     StarterCacheConfig
	entries map[string]*StarterEntry
	dirty   bool

	warmMu      sync.Mutex
	warmCancel  context.CancelFunc
	warmRunMu   sync.Mutex
	warmTrigger chan struct{}
	// warmRerun records that a non-forced WarmDue found warmRunMu busy (e.g. the
	// loop consumed a trigger while an admin force-warm ran). The holder re-arms
	// the trigger when it releases warmRunMu so the wake-up is not lost.
	warmRerun atomic.Bool

	warming        atomic.Bool
	toolsReordered atomic.Int64
	totalDeduped   atomic.Int64
	totalWarms     atomic.Int64
	totalWarmHits  atomic.Int64
	totalWarmFails atomic.Int64
	lastWarmAt     atomic.Value // time.Time
}

func newStarterCache(cfg StarterCacheConfig, router *Router) *StarterCache {
	sc := &StarterCache{
		cfg:         cfg,
		router:      router,
		entries:     make(map[string]*StarterEntry),
		warmTrigger: make(chan struct{}, 1),
	}
	sc.loadFromDisk(cfg.PersistPath)
	return sc
}

func (sc *StarterCache) triggerWarm() {
	if sc == nil || sc.warmTrigger == nil {
		return
	}
	select {
	case sc.warmTrigger <- struct{}{}:
	default:
	}
}

func (sc *StarterCache) getCfg() StarterCacheConfig {
	sc.mu.RLock()
	c := sc.cfg
	sc.mu.RUnlock()
	return c
}

func (sc *StarterCache) applyConfig(nextCfg StarterCacheConfig) {
	sc.mu.Lock()
	oldPath := sc.cfg.PersistPath
	oldCanon := sc.cfg.CanonicalizeTools
	sc.cfg = nextCfg
	needSwapDisk := oldPath != nextCfg.PersistPath
	normalized := 0
	if nextCfg.CanonicalizeTools && !oldCanon {
		normalized = sc.normalizeStoredToolsLocked()
		sc.dedupeLocked()
	}
	sc.mu.Unlock()

	if needSwapDisk {
		if oldPath != "" {
			sc.saveToPath(oldPath)
		}
		if nextCfg.PersistPath != "" {
			sc.loadFromDisk(nextCfg.PersistPath)
		}
	} else if normalized > 0 {
		sc.saveToDisk()
		sc.triggerWarm()
	}
}

// canonicalizeTools deterministically sorts the top-level OpenAI "tools" array by tool name.
// If tools is absent, has <=1 entry, or is already sorted, returns body untouched (zero-copy).
func canonicalizeTools(body []byte) ([]byte, bool, int) {
	if !bytes.Contains(body, []byte(`"tools"`)) {
		return body, false, 0
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return body, false, 0
	}
	rawTools, ok := top["tools"]
	if !ok {
		return body, false, 0
	}
	trimmed := bytes.TrimSpace(rawTools)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return body, false, 0
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(trimmed, &tools); err != nil {
		return body, false, 0
	}
	if len(tools) <= 1 {
		return body, false, len(tools)
	}

	type keyedTool struct {
		key string
		raw json.RawMessage
	}
	items := make([]keyedTool, len(tools))
	for i, raw := range tools {
		items[i] = keyedTool{
			key: extractToolSortKey(raw),
			raw: raw,
		}
	}
	if sort.SliceIsSorted(items, func(i, j int) bool { return items[i].key < items[j].key }) {
		return body, false, len(tools)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].key < items[j].key })

	sortedTools := make([]json.RawMessage, len(items))
	for i, it := range items {
		sortedTools[i] = it.raw
	}
	newToolsRaw, err := json.Marshal(sortedTools)
	if err != nil {
		return body, false, len(tools)
	}
	top["tools"] = newToolsRaw
	out, err := json.Marshal(top)
	if err != nil {
		return body, false, len(tools)
	}
	return out, true, len(tools)
}

func extractToolSortKey(raw json.RawMessage) string {
	var th struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Namespace json.RawMessage `json:"namespace"`
		Function  struct {
			Name      string          `json:"name"`
			Namespace json.RawMessage `json:"namespace"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &th); err != nil {
		return string(bytes.TrimSpace(raw))
	}
	name := th.Function.Name
	if name == "" {
		name = th.Name
	}
	ns := extractNamespaceName(th.Function.Namespace)
	if ns == "" {
		ns = extractNamespaceName(th.Namespace)
	}
	return th.Type + "|" + ns + "|" + name
}

func extractNamespaceName(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	if b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) == nil {
			return s
		}
	}
	if b[0] == '{' {
		var obj struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(b, &obj) == nil {
			return obj.Name
		}
	}
	return ""
}

// prefixOptionKeys are request parameters that alter DeepSeek-V4.1's rendered prefix before the first user turn.
var prefixOptionKeys = []string{
	"reasoning_effort",
	"chat_template_kwargs",
	"enable_thinking",
	"thinking",
	"response_format",
}

func compactJSONBytes(raw []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return buf.Bytes()
	}
	return bytes.TrimSpace(raw)
}

// canonicalJSONBytes parses JSON with UseNumber and re-marshals it so object keys
// are deterministically sorted and whitespace is stripped.
func canonicalJSONBytes(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return compactJSONBytes(trimmed)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return compactJSONBytes(trimmed)
	}
	return out
}

// canonicalToolsBytes canonicalizes a JSON tools array. When sortTools is true,
// array elements are stably sorted by tool sort key; when false, the original
// element order is preserved because requests are forwarded unmodified.
func canonicalToolsBytes(raw json.RawMessage, sortTools bool) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '[' {
		var tools []json.RawMessage
		if json.Unmarshal(trimmed, &tools) == nil {
			if len(tools) == 0 {
				return nil
			}
			type keyed struct {
				key string
				raw json.RawMessage
			}
			items := make([]keyed, len(tools))
			for i, t := range tools {
				items[i] = keyed{
					key: extractToolSortKey(t),
					raw: json.RawMessage(canonicalJSONBytes(t)),
				}
			}
			if sortTools && len(items) > 1 {
				sort.SliceStable(items, func(i, j int) bool { return items[i].key < items[j].key })
			}
			sorted := make([]json.RawMessage, len(items))
			for i, it := range items {
				sorted[i] = it.raw
			}
			if out, err := json.Marshal(sorted); err == nil {
				return out
			}
		}
	}
	return canonicalJSONBytes(trimmed)
}

func starterCompatKey(origin, model string, extraOpts map[string]json.RawMessage, tools json.RawMessage, sortTools bool) string {
	h := sha256.New()
	h.Write([]byte("compat-v1|"))
	h.Write([]byte(normalizeOriginTarget(origin)))
	h.Write([]byte("|"))
	h.Write([]byte(strings.TrimSpace(model)))
	h.Write([]byte("|"))
	for _, k := range prefixOptionKeys {
		h.Write([]byte(k))
		h.Write([]byte("="))
		if v, ok := extraOpts[k]; ok {
			h.Write(canonicalJSONBytes(v))
		}
		h.Write([]byte(";"))
	}
	h.Write([]byte("|tools="))
	if ct := canonicalToolsBytes(tools, sortTools); len(ct) > 0 {
		th := sha256.Sum256(ct)
		h.Write(th[:])
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func computeStarterFamilyHash(model string, extraOpts map[string]json.RawMessage, toolsRaw json.RawMessage, sysMsgs []json.RawMessage, canonicalizeTools bool) string {
	h := sha256.New()
	h.Write([]byte("v1|"))
	h.Write([]byte(strings.TrimSpace(model)))
	h.Write([]byte("|"))
	for _, k := range prefixOptionKeys {
		h.Write([]byte(k))
		h.Write([]byte("="))
		if v, ok := extraOpts[k]; ok {
			h.Write(canonicalJSONBytes(v))
		}
		h.Write([]byte(";"))
	}
	h.Write([]byte("|tools="))
	if ct := canonicalToolsBytes(toolsRaw, canonicalizeTools); len(ct) > 0 {
		th := sha256.Sum256(ct)
		h.Write(th[:])
	}
	h.Write([]byte("|head="))
	if len(sysMsgs) > 0 {
		headText := extractMessagePlainText(sysMsgs[0])
		if len(headText) > starterHeadSigBytes {
			headText = truncateUTF8(headText, starterHeadSigBytes)
		}
		h.Write([]byte(headText))
	} else {
		h.Write([]byte("<no-sys>"))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func extractStarterTemplate(body []byte, userAgent string, minTokens, maxTokens int) *StarterTemplate {
	return extractStarterTemplateWithOptions(body, userAgent, minTokens, maxTokens, true)
}

func extractStarterTemplateWithOptions(body []byte, userAgent string, minTokens, maxTokens int, canonicalizeTools bool) *StarterTemplate {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil
	}
	rawMsgs, ok := top["messages"]
	if !ok {
		return nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil || len(msgs) == 0 {
		return nil
	}

	var sysMsgs []json.RawMessage
	sysBytes := 0
	sysEst := 0
	for _, m := range msgs {
		var hdr struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(m, &hdr); err != nil {
			break
		}
		if hdr.Role != "system" && hdr.Role != "developer" {
			break
		}
		if bytes.Contains(hdr.Content, []byte(`"image_url"`)) || bytes.Contains(hdr.Content, []byte(`"input_image"`)) {
			return nil
		}
		trimmed := bytes.TrimSpace(m)
		sysMsgs = append(sysMsgs, append(json.RawMessage(nil), trimmed...))
		sysBytes += len(trimmed)
		sysEst += estimateMessageTokens(trimmed)
	}

	var toolsRaw json.RawMessage
	toolsCount := 0
	toolsEst := 0
	if rawT, ok := top["tools"]; ok {
		t := bytes.TrimSpace(rawT)
		if len(t) >= 2 && t[0] == '[' && !bytes.Equal(t, []byte("[]")) {
			var arr []json.RawMessage
			if json.Unmarshal(t, &arr) == nil && len(arr) > 0 {
				toolsRaw = append(json.RawMessage(nil), t...)
				toolsCount = len(arr)
				toolsEst = estimateTextTokens(string(t))
			}
		}
	}

	if len(sysMsgs) == 0 && toolsCount == 0 {
		return nil
	}
	if sysBytes+len(toolsRaw) > maxStarterBodyBytes {
		return nil
	}
	totalEst := sysEst + toolsEst
	if totalEst < minTokens || totalEst > maxTokens {
		return nil
	}

	model := "DeepSeek-V4.1-Flash-1017"
	if rawM, ok := top["model"]; ok {
		var m string
		if json.Unmarshal(rawM, &m) == nil && strings.TrimSpace(m) != "" {
			model = strings.TrimSpace(m)
		}
	}

	extraOpts := make(map[string]json.RawMessage)
	for _, k := range prefixOptionKeys {
		if v, ok := top[k]; ok {
			tv := bytes.TrimSpace(v)
			if len(tv) > 0 && !bytes.Equal(tv, []byte("null")) {
				extraOpts[k] = append(json.RawMessage(nil), tv...)
			}
		}
	}

	familyHash := computeStarterFamilyHash(model, extraOpts, toolsRaw, sysMsgs, canonicalizeTools)

	return &StarterTemplate{
		FamilyHash: familyHash,
		Model:      model,
		ClientHint: sanitizeClientHint(userAgent),
		SystemMsgs: sysMsgs,
		Tools:      toolsRaw,
		ToolsCount: toolsCount,
		ExtraOpts:  extraOpts,
		EstTokens:  totalEst,
	}
}

func sanitizeClientHint(ua string) string {
	ua = strings.TrimSpace(ua)
	if len(ua) > 80 {
		ua = ua[:80]
	}
	return ua
}

func extractMessagePlainText(raw json.RawMessage) string {
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return ""
	}
	c := bytes.TrimSpace(msg.Content)
	if len(c) == 0 {
		return ""
	}
	if c[0] == '"' {
		var s string
		if json.Unmarshal(c, &s) == nil {
			return s
		}
	}
	if c[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(c, &parts) == nil {
			var sb strings.Builder
			for i, p := range parts {
				if p.Text != "" {
					if i > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(p.Text)
				}
			}
			return sb.String()
		}
	}
	return ""
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// commonPrefixClean returns the longest common UTF-8 prefix of a and b, snapped back to a clean newline/space boundary.
func commonPrefixClean(a, b string) string {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	if i == len(a) {
		return a
	}
	if i == len(b) {
		return b
	}
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	prefix := a[:i]
	if nl := strings.LastIndexByte(prefix, '\n'); nl > 0 && len(prefix)-nl <= 256 {
		return strings.TrimRightFunc(prefix[:nl], unicode.IsSpace)
	}
	for j := len(prefix) - 1; j >= 0 && len(prefix)-j <= 64; j-- {
		if prefix[j] == ' ' || prefix[j] == '\t' || prefix[j] == '\n' {
			return strings.TrimRightFunc(prefix[:j], unicode.IsSpace)
		}
	}
	return prefix
}

func systemMsgsEqual(a, b []json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(bytes.TrimSpace(a[i]), bytes.TrimSpace(b[i])) {
			return false
		}
	}
	return true
}

func shrinkSystemMessages(existing, incoming []json.RawMessage) ([]json.RawMessage, bool, bool) {
	if systemMsgsEqual(existing, incoming) {
		return existing, false, true
	}
	minLen := len(existing)
	if len(incoming) < minLen {
		minLen = len(incoming)
	}
	var out []json.RawMessage
	for i := 0; i < minLen; i++ {
		eb := bytes.TrimSpace(existing[i])
		ib := bytes.TrimSpace(incoming[i])
		if bytes.Equal(eb, ib) {
			out = append(out, eb)
			continue
		}
		shrunkMsg, ok := shrinkSingleSystemMessage(eb, ib)
		if ok {
			out = append(out, shrunkMsg)
		}
		break
	}
	if len(out) == 0 {
		return nil, false, false
	}
	// A stored message still in the client's JSON form (another key order or
	// spacing) is the same message as its re-encoded prefix, so it has not
	// shrunk.
	if systemMsgsNormalizedEqual(existing, out) {
		return existing, false, true
	}
	return out, true, true
}

func shrinkSingleSystemMessage(aRaw, bRaw json.RawMessage) (json.RawMessage, bool) {
	var aMsg, bMsg struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(aRaw, &aMsg) != nil || json.Unmarshal(bRaw, &bMsg) != nil {
		return nil, false
	}
	if aMsg.Role != bMsg.Role {
		return nil, false
	}
	ac := bytes.TrimSpace(aMsg.Content)
	bc := bytes.TrimSpace(bMsg.Content)

	if len(ac) > 0 && ac[0] == '"' && len(bc) > 0 && bc[0] == '"' {
		var as, bs string
		if json.Unmarshal(ac, &as) != nil || json.Unmarshal(bc, &bs) != nil {
			return nil, false
		}
		lcp := commonPrefixClean(as, bs)
		if len(lcp) < starterLCPMinBytes {
			return nil, false
		}
		b, err := json.Marshal(map[string]any{
			"role":    aMsg.Role,
			"content": lcp,
		})
		if err != nil {
			return nil, false
		}
		return b, true
	}

	if len(ac) > 0 && ac[0] == '[' && len(bc) > 0 && bc[0] == '[' {
		var aParts, bParts []map[string]any
		if json.Unmarshal(ac, &aParts) != nil || json.Unmarshal(bc, &bParts) != nil {
			return nil, false
		}
		minP := len(aParts)
		if len(bParts) < minP {
			minP = len(bParts)
		}
		var kept []map[string]any
		totalBytes := 0
		for i := 0; i < minP; i++ {
			at, _ := aParts[i]["type"].(string)
			bt, _ := bParts[i]["type"].(string)
			if at != "text" || bt != "text" {
				break
			}
			as, _ := aParts[i]["text"].(string)
			bs, _ := bParts[i]["text"].(string)
			if as == bs {
				kept = append(kept, map[string]any{"type": "text", "text": as})
				totalBytes += len(as)
				continue
			}
			lcp := commonPrefixClean(as, bs)
			if len(lcp) >= starterLCPMinBytes || (totalBytes >= starterLCPMinBytes && len(lcp) >= 256) {
				kept = append(kept, map[string]any{"type": "text", "text": lcp})
				totalBytes += len(lcp)
			}
			break
		}
		if totalBytes < starterLCPMinBytes || len(kept) == 0 {
			return nil, false
		}
		b, err := json.Marshal(map[string]any{
			"role":    aMsg.Role,
			"content": kept,
		})
		if err != nil {
			return nil, false
		}
		return b, true
	}

	return nil, false
}

func estimateStarterTokens(sysMsgs []json.RawMessage, tools json.RawMessage) int {
	total := 0
	for _, m := range sysMsgs {
		total += estimateMessageTokens(m)
	}
	if len(tools) > 0 {
		total += estimateTextTokens(string(tools))
	}
	return total
}

func systemMsgsNormalizedEqual(a, b []json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		at := bytes.TrimSpace(a[i])
		bt := bytes.TrimSpace(b[i])
		if bytes.Equal(at, bt) {
			continue
		}
		if !bytes.Equal(canonicalJSONBytes(at), canonicalJSONBytes(bt)) {
			return false
		}
	}
	return true
}

// sortToolsArray deterministically sorts a JSON tools array by tool sort key.
// Returns (sorted, true) only when the array order actually changed.
func sortToolsArray(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return raw, false
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(trimmed, &tools); err != nil || len(tools) <= 1 {
		return raw, false
	}
	type keyedTool struct {
		key string
		raw json.RawMessage
	}
	items := make([]keyedTool, len(tools))
	for i, t := range tools {
		items[i] = keyedTool{key: extractToolSortKey(t), raw: t}
	}
	if sort.SliceIsSorted(items, func(i, j int) bool { return items[i].key < items[j].key }) {
		return raw, false
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].key < items[j].key })
	sorted := make([]json.RawMessage, len(items))
	for i, it := range items {
		sorted[i] = it.raw
	}
	out, err := json.Marshal(sorted)
	if err != nil {
		return raw, false
	}
	return out, true
}

// normalizeStoredToolsLocked sorts retained entry.Tools arrays when canonicalize_tools
// is enabled so persisted starters from an earlier uncanonicalized run warm and seed
// the exact tool ordering used by live requests.
func (sc *StarterCache) normalizeStoredToolsLocked() int {
	if !sc.cfg.CanonicalizeTools {
		return 0
	}
	updated := 0
	keys := make([]string, 0, len(sc.entries))
	for k := range sc.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e, ok := sc.entries[k]
		if !ok || len(e.Tools) == 0 {
			continue
		}
		if sorted, changed := sortToolsArray(e.Tools); changed {
			e.Tools = sorted
			e.LastWarmed = time.Time{}
			e.NeedsWarm = true
			e.LastWarmAttempt = time.Time{}
			newHash := computeStarterFamilyHash(e.Model, e.ExtraOpts, e.Tools, e.SystemMsgs, true)
			if newHash != "" && newHash != e.Hash {
				delete(sc.entries, k)
				if existing, dup := sc.entries[newHash]; dup {
					if systemMsgsNormalizedEqual(existing.SystemMsgs, e.SystemMsgs) {
						sc.mergeEntryIntoLocked(existing, e, existing.SystemMsgs, false)
						sc.totalDeduped.Add(1)
					} else if !e.Pinned {
						if shrunk, didShrink, okShrink := shrinkSystemMessages(existing.SystemMsgs, e.SystemMsgs); okShrink && (!didShrink || !existing.Pinned) && (!didShrink || estimateStarterTokens(shrunk, existing.Tools) >= sc.cfg.MinTokens) {
							sc.mergeEntryIntoLocked(existing, e, shrunk, didShrink)
							sc.totalDeduped.Add(1)
						} else {
							altHash := newHash + "-" + k[:min(8, len(k))]
							e.Hash = altHash
							sc.entries[altHash] = e
						}
					} else {
						altHash := newHash + "-" + k[:min(8, len(k))]
						e.Hash = altHash
						sc.entries[altHash] = e
					}
				} else {
					e.Hash = newHash
					sc.entries[newHash] = e
				}
			}
			sc.dirty = true
			updated++
		}
	}
	return updated
}

func (sc *StarterCache) entryCompatKey(e *StarterEntry) string {
	return starterCompatKey(e.OriginTarget, e.Model, e.ExtraOpts, e.Tools, sc.cfg.CanonicalizeTools)
}

func (sc *StarterCache) mergeEntryIntoLocked(dst, src *StarterEntry, mergedMsgs []json.RawMessage, didShrink bool) {
	wasQualified := dst.Pinned || dst.Hits >= int64(sc.cfg.MinHits)
	srcWasPinned := src.Pinned && !dst.Pinned
	dst.Hits += src.Hits
	dst.Pinned = dst.Pinned || src.Pinned
	if (dst.Label == "" && src.Label != "") || (srcWasPinned && src.Label != "") {
		dst.Label = src.Label
	}
	if dst.ClientHint == "" && src.ClientHint != "" {
		dst.ClientHint = src.ClientHint
	}
	if !src.FirstSeen.IsZero() && (dst.FirstSeen.IsZero() || src.FirstSeen.Before(dst.FirstSeen)) {
		dst.FirstSeen = src.FirstSeen
	}
	if src.LastSeen.After(dst.LastSeen) {
		dst.LastSeen = src.LastSeen
	}
	if src.LastUsed.After(dst.LastUsed) {
		dst.LastUsed = src.LastUsed
	}
	if didShrink {
		dst.SystemMsgs = mergedMsgs
		dst.EstTokens = estimateStarterTokens(mergedMsgs, dst.Tools)
		dst.LCPShrunk = true
		dst.LastWarmed = time.Time{}
		dst.NeedsWarm = true
		dst.LastWarmAttempt = time.Time{}
	} else {
		if src.LastWarmed.After(dst.LastWarmed) {
			dst.LastWarmed = src.LastWarmed
			dst.LastWarmTarget = src.LastWarmTarget
			dst.LastWarmPrompt = src.LastWarmPrompt
			dst.LastWarmCached = src.LastWarmCached
			dst.LastWarmMs = src.LastWarmMs
			dst.LastWarmErr = src.LastWarmErr
		}
		if src.NeedsWarm && dst.LastWarmed.IsZero() {
			dst.NeedsWarm = true
		}
		if !wasQualified && (dst.Pinned || dst.Hits >= int64(sc.cfg.MinHits)) && dst.LastWarmed.IsZero() {
			dst.NeedsWarm = true
		}
	}
}

// dedupeLocked merges duplicate or prefix-overlapping entries within the same compatibility group
// (same origin target, model, canonical extra options, and canonical tools).
func (sc *StarterCache) dedupeLocked() int {
	if len(sc.entries) <= 1 {
		return 0
	}
	groups := make(map[string][]*StarterEntry)
	for _, e := range sc.entries {
		key := sc.entryCompatKey(e)
		groups[key] = append(groups[key], e)
	}
	mergedTotal := 0
	for _, grp := range groups {
		if len(grp) <= 1 {
			continue
		}
		sort.Slice(grp, func(i, j int) bool {
			if grp[i].Pinned != grp[j].Pinned {
				return grp[i].Pinned
			}
			if grp[i].Hits != grp[j].Hits {
				return grp[i].Hits > grp[j].Hits
			}
			if !grp[i].LastSeen.Equal(grp[j].LastSeen) {
				return grp[i].LastSeen.After(grp[j].LastSeen)
			}
			return grp[i].Hash < grp[j].Hash
		})

		kept := make([]*StarterEntry, 0, len(grp))
		for _, cand := range grp {
			absorbed := false
			for _, rep := range kept {
				if systemMsgsNormalizedEqual(rep.SystemMsgs, cand.SystemMsgs) {
					sc.mergeEntryIntoLocked(rep, cand, rep.SystemMsgs, false)
					delete(sc.entries, cand.Hash)
					mergedTotal++
					absorbed = true
					break
				}
				if cand.Pinned {
					continue
				}
				shrunk, didShrink, ok := shrinkSystemMessages(rep.SystemMsgs, cand.SystemMsgs)
				if !ok {
					continue
				}
				if didShrink && rep.Pinned {
					continue
				}
				if didShrink && estimateStarterTokens(shrunk, rep.Tools) < sc.cfg.MinTokens {
					continue
				}
				sc.mergeEntryIntoLocked(rep, cand, shrunk, didShrink)
				delete(sc.entries, cand.Hash)
				mergedTotal++
				absorbed = true
				break
			}
			if !absorbed {
				kept = append(kept, cand)
			}
		}
	}
	if mergedTotal > 0 {
		sc.dirty = true
		sc.totalDeduped.Add(int64(mergedTotal))
	}
	return mergedTotal
}

func (sc *StarterCache) findCompatMatchLocked(tmpl *StarterTemplate, origin string) (*StarterEntry, []json.RawMessage, bool, bool) {
	compat := starterCompatKey(origin, tmpl.Model, tmpl.ExtraOpts, tmpl.Tools, sc.cfg.CanonicalizeTools)
	var cands []*StarterEntry
	for _, e := range sc.entries {
		if sc.entryCompatKey(e) == compat {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return nil, nil, false, false
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Pinned != cands[j].Pinned {
			return cands[i].Pinned
		}
		if cands[i].Hits != cands[j].Hits {
			return cands[i].Hits > cands[j].Hits
		}
		return cands[i].LastSeen.After(cands[j].LastSeen)
	})

	for _, e := range cands {
		if systemMsgsNormalizedEqual(e.SystemMsgs, tmpl.SystemMsgs) {
			return e, e.SystemMsgs, false, true
		}
	}
	for _, e := range cands {
		shrunk, didShrink, ok := shrinkSystemMessages(e.SystemMsgs, tmpl.SystemMsgs)
		if !ok {
			continue
		}
		if didShrink && e.Pinned {
			continue
		}
		if didShrink && estimateStarterTokens(shrunk, e.Tools) < sc.cfg.MinTokens {
			continue
		}
		return e, shrunk, didShrink, true
	}
	return nil, nil, false, false
}

// sharesStoredPrefixLocked reports whether tmpl can be counted as a hit on e:
// identical system messages, e's messages are a prefix of tmpl's, or e can be
// LCP-shrunk to a common prefix (not pinned, still >= MinTokens). These are the
// same conditions findCompatMatchLocked uses. A request that merely shares the
// family head (first bytes) but diverges before any usable common prefix is not
// a hit on e and is tracked as its own entry.
func (sc *StarterCache) sharesStoredPrefixLocked(e *StarterEntry, tmpl *StarterTemplate) bool {
	if systemMsgsNormalizedEqual(e.SystemMsgs, tmpl.SystemMsgs) {
		return true
	}
	shrunk, didShrink, ok := shrinkSystemMessages(e.SystemMsgs, tmpl.SystemMsgs)
	if !ok {
		return false
	}
	if !didShrink {
		return true
	}
	return !e.Pinned && estimateStarterTokens(shrunk, e.Tools) >= sc.cfg.MinTokens
}

// starterAltKeyLocked returns a free entries key for a template whose family hash
// is already taken by an entry it must not overwrite (other origin, other
// compatibility group, or content that does not share the stored prefix).
// The first candidate keeps the historical "<family>-<compat[:8]>" form.
func (sc *StarterCache) starterAltKeyLocked(family, compat string, sysMsgs []json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(compat))
	for _, m := range sysMsgs {
		h.Write([]byte{0})
		h.Write(bytes.TrimSpace(m))
	}
	variant := hex.EncodeToString(h.Sum(nil))
	cands := []string{compat[:min(8, len(compat))], variant[:8], variant[:16], variant}
	for _, c := range cands {
		if _, taken := sc.entries[family+"-"+c]; !taken {
			return family + "-" + c
		}
	}
	for i := 2; ; i++ {
		k := fmt.Sprintf("%s-%s-%d", family, variant[:8], i)
		if _, taken := sc.entries[k]; !taken {
			return k
		}
	}
}

func (sc *StarterCache) Observe(tmpl *StarterTemplate) {
	if tmpl == nil {
		return
	}
	cfg := sc.getCfg()
	if !cfg.Enabled {
		return
	}
	origin := normalizeOriginTarget(tmpl.OriginTarget)
	if sc.router != nil && sc.router.getTarget() != "local" && origin != "external" {
		return
	}
	now := time.Now()
	shouldTriggerWarm := false

	sc.mu.Lock()
	tmplCompat := starterCompatKey(origin, tmpl.Model, tmpl.ExtraOpts, tmpl.Tools, cfg.CanonicalizeTools)
	if existing, ok := sc.entries[tmpl.FamilyHash]; ok && sc.entryCompatKey(existing) == tmplCompat && sc.sharesStoredPrefixLocked(existing, tmpl) {
		if normalizeOriginTarget(existing.OriginTarget) != origin {
			entry := &StarterEntry{
				Hash:         tmpl.FamilyHash,
				OriginTarget: origin,
				Model:        tmpl.Model,
				ClientHint:   tmpl.ClientHint,
				SystemMsgs:   tmpl.SystemMsgs,
				Tools:        tmpl.Tools,
				ToolsCount:   tmpl.ToolsCount,
				ExtraOpts:    tmpl.ExtraOpts,
				EstTokens:    tmpl.EstTokens,
				Hits:         1,
				FirstSeen:    now,
				LastSeen:     now,
				LastUsed:     now,
			}
			if cfg.MinHits <= 1 {
				entry.NeedsWarm = true
				shouldTriggerWarm = true
			}
			sc.entries[tmpl.FamilyHash] = entry
			sc.dirty = true
			sc.mu.Unlock()
			if shouldTriggerWarm {
				sc.triggerWarm()
			}
			return
		}
		wasQualified := existing.Pinned || existing.Hits >= int64(cfg.MinHits)
		existing.Hits++
		existing.LastSeen = now
		existing.LastUsed = now
		// Exact hits also change eviction order and expiry. Save them on the
		// next normal flush without scheduling a redundant warm-up.
		sc.dirty = true
		if existing.ClientHint == "" && tmpl.ClientHint != "" {
			existing.ClientHint = tmpl.ClientHint
		}
		didShrink := false
		if !existing.Pinned && !systemMsgsNormalizedEqual(existing.SystemMsgs, tmpl.SystemMsgs) {
			if shrunk, shrunkFlag, ok := shrinkSystemMessages(existing.SystemMsgs, tmpl.SystemMsgs); ok && shrunkFlag {
				newEst := estimateStarterTokens(shrunk, existing.Tools)
				if newEst >= cfg.MinTokens {
					existing.SystemMsgs = shrunk
					existing.EstTokens = newEst
					existing.LCPShrunk = true
					existing.LastWarmed = time.Time{}
					existing.NeedsWarm = true
					existing.LastWarmAttempt = time.Time{}
					didShrink = true
					sc.router.log.Info("starter LCP-shrunk", "provider", sc.router.name, "family", existing.Hash[:min(12, len(existing.Hash))], "client", existing.ClientHint, "est_tokens", existing.EstTokens, "hits", existing.Hits)
					sc.dedupeLocked()
				}
			}
		}
		nowQualified := existing.Pinned || existing.Hits >= int64(cfg.MinHits)
		if !wasQualified && nowQualified {
			if existing.LastWarmed.IsZero() {
				existing.NeedsWarm = true
			}
			shouldTriggerWarm = true
			sc.router.log.Info("starter auto-qualified", "provider", sc.router.name, "family", existing.Hash[:min(12, len(existing.Hash))], "client", existing.ClientHint, "est_tokens", existing.EstTokens, "tools", existing.ToolsCount, "hits", existing.Hits)
		} else if didShrink && nowQualified {
			shouldTriggerWarm = true
		}
		sc.mu.Unlock()
		if shouldTriggerWarm {
			sc.triggerWarm()
		}
		return
	}

	if matched, shrunk, didShrink, ok := sc.findCompatMatchLocked(tmpl, origin); ok {
		wasQualified := matched.Pinned || matched.Hits >= int64(cfg.MinHits)
		matched.Hits++
		matched.LastSeen = now
		matched.LastUsed = now
		if matched.ClientHint == "" && tmpl.ClientHint != "" {
			matched.ClientHint = tmpl.ClientHint
		}
		if didShrink {
			matched.SystemMsgs = shrunk
			matched.EstTokens = estimateStarterTokens(shrunk, matched.Tools)
			matched.LCPShrunk = true
			matched.LastWarmed = time.Time{}
			matched.NeedsWarm = true
			matched.LastWarmAttempt = time.Time{}
			sc.router.log.Info("starter deduped & LCP-shrunk", "provider", sc.router.name, "family", matched.Hash[:min(12, len(matched.Hash))], "incoming", tmpl.FamilyHash[:min(12, len(tmpl.FamilyHash))], "est_tokens", matched.EstTokens, "hits", matched.Hits)
			sc.dedupeLocked()
		}
		sc.totalDeduped.Add(1)
		sc.dirty = true
		nowQualified := matched.Pinned || matched.Hits >= int64(cfg.MinHits)
		if !wasQualified && nowQualified {
			if matched.LastWarmed.IsZero() {
				matched.NeedsWarm = true
			}
			shouldTriggerWarm = true
			sc.router.log.Info("starter auto-qualified", "provider", sc.router.name, "family", matched.Hash[:min(12, len(matched.Hash))], "client", matched.ClientHint, "est_tokens", matched.EstTokens, "tools", matched.ToolsCount, "hits", matched.Hits)
		} else if didShrink && nowQualified {
			shouldTriggerWarm = true
		}
		sc.mu.Unlock()
		if shouldTriggerWarm {
			sc.triggerWarm()
		}
		return
	}

	storeHash := tmpl.FamilyHash
	if _, exists := sc.entries[storeHash]; exists {
		// Reaching here means the entry at the family hash did not match this
		// template (other origin, compatibility group or non-shared prefix):
		// track the template separately instead of overwriting that entry and
		// its pin, label and hits.
		storeHash = sc.starterAltKeyLocked(tmpl.FamilyHash, tmplCompat, tmpl.SystemMsgs)
	}
	entry := &StarterEntry{
		Hash:         storeHash,
		OriginTarget: origin,
		Model:        tmpl.Model,
		ClientHint:   tmpl.ClientHint,
		SystemMsgs:   tmpl.SystemMsgs,
		Tools:        tmpl.Tools,
		ToolsCount:   tmpl.ToolsCount,
		ExtraOpts:    tmpl.ExtraOpts,
		EstTokens:    tmpl.EstTokens,
		Hits:         1,
		FirstSeen:    now,
		LastSeen:     now,
		LastUsed:     now,
	}
	if cfg.MinHits <= 1 {
		entry.NeedsWarm = true
		shouldTriggerWarm = true
	}
	sc.entries[storeHash] = entry
	sc.trimLockedProtect(storeHash)
	sc.dirty = true
	sc.mu.Unlock()
	if shouldTriggerWarm {
		sc.triggerWarm()
	}
}

func (sc *StarterCache) enforceTarget(routerTarget string) {
	if routerTarget == "local" {
		return
	}
	sc.mu.Lock()
	removed := 0
	for k, e := range sc.entries {
		if normalizeOriginTarget(e.OriginTarget) != "external" {
			delete(sc.entries, k)
			removed++
		}
	}
	if removed > 0 {
		sc.dirty = true
	}
	sc.mu.Unlock()
	if removed > 0 {
		sc.router.log.Info("purged non-external starter prefixes after target change", "provider", sc.router.name, "removed", removed)
		sc.saveToDisk()
	}
}

func (sc *StarterCache) trimLocked() {
	sc.trimLockedProtect("")
}

// trimLockedProtect enforces TTL and MaxEntries. The entry keyed protect (one
// just admitted by Observe) is not chosen for capacity eviction while another
// unpinned entry can go instead; otherwise a full cache of hits>=2 entries
// would evict every new family at hits=1 and it could never qualify.
func (sc *StarterCache) trimLockedProtect(protect string) {
	ttl := time.Duration(sc.cfg.EntryTTLHours) * time.Hour
	now := time.Now()
	for k, e := range sc.entries {
		if !e.Pinned && now.Sub(e.LastSeen) > ttl {
			delete(sc.entries, k)
			sc.dirty = true
		}
	}
	if len(sc.entries) <= sc.cfg.MaxEntries {
		return
	}
	all := make([]*StarterEntry, 0, len(sc.entries))
	for _, e := range sc.entries {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Pinned != all[j].Pinned {
			return all[i].Pinned
		}
		if all[i].Hits != all[j].Hits {
			return all[i].Hits > all[j].Hits
		}
		return all[i].LastSeen.After(all[j].LastSeen)
	})
	if protect != "" {
		// Swap the protected entry with the lowest-ranked unpinned entry that
		// would otherwise be kept, so that one is evicted in its place.
		pi := -1
		for i := sc.cfg.MaxEntries; i < len(all); i++ {
			if all[i].Hash == protect {
				pi = i
				break
			}
		}
		if pi >= 0 {
			for j := sc.cfg.MaxEntries - 1; j >= 0; j-- {
				if !all[j].Pinned {
					all[j], all[pi] = all[pi], all[j]
					break
				}
			}
		}
	}
	for _, e := range all[sc.cfg.MaxEntries:] {
		if !e.Pinned {
			delete(sc.entries, e.Hash)
			sc.dirty = true
		}
	}
}

func (sc *StarterCache) loadFromDisk(path string) {
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			sc.router.log.Warn("starter load failed", "provider", sc.router.name, "path", path, "err", err)
		}
		return
	}
	var list []*StarterEntry
	if err := json.Unmarshal(data, &list); err != nil {
		sc.router.log.Warn("starter parse failed", "provider", sc.router.name, "path", path, "err", err)
		return
	}
	routerTarget := sc.router.getTarget()
	sc.mu.Lock()
	dropped := 0
	for _, e := range list {
		if e != nil && e.Hash != "" {
			if routerTarget != "local" && normalizeOriginTarget(e.OriginTarget) != "external" {
				dropped++
				continue
			}
			e.LastWarmed = time.Time{}
			e.NeedsWarm = true
			sc.entries[e.Hash] = e
		}
	}
	if dropped > 0 {
		sc.dirty = true
	}
	sc.normalizeStoredToolsLocked()
	deduped := sc.dedupeLocked()
	sc.trimLocked()
	needSave := sc.dirty
	count := len(sc.entries)
	sc.mu.Unlock()
	if needSave {
		sc.saveToPath(path)
	}
	sc.router.log.Info("loaded starter prefixes", "provider", sc.router.name, "count", count, "dropped", dropped, "deduped", deduped, "path", path)
}

func (sc *StarterCache) saveToDisk() {
	sc.saveToPath(sc.getCfg().PersistPath)
}

func (sc *StarterCache) saveToPath(path string) {
	if path == "" {
		return
	}
	// A warm-up and shutdown can both persist the cache. Serialize the
	// snapshot through rename so an older save cannot replace a newer one.
	sc.saveMu.Lock()
	defer sc.saveMu.Unlock()
	sc.mu.Lock()
	if !sc.dirty {
		sc.mu.Unlock()
		return
	}
	sc.trimLocked()
	minHits := sc.cfg.MinHits
	list := make([]*StarterEntry, 0, len(sc.entries))
	for _, e := range sc.entries {
		if e.Pinned || e.Hits >= int64(minHits) {
			cp := *e
			list = append(list, &cp)
		}
	}
	sc.dirty = false
	sc.mu.Unlock()

	saved := false
	defer func() {
		if !saved {
			sc.mu.Lock()
			sc.dirty = true
			sc.mu.Unlock()
		}
	}()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		sc.router.log.Warn("starter mkdir failed", "provider", sc.router.name, "path", path, "err", err)
		return
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		sc.router.log.Warn("starter marshal failed", "provider", sc.router.name, "err", err)
		return
	}
	// During a worker handoff the old and new processes can share a path.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".starter-*.tmp")
	if err != nil {
		sc.router.log.Warn("starter temp creation failed", "provider", sc.router.name, "path", path, "err", err)
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		sc.router.log.Warn("starter temp write failed", "provider", sc.router.name, "path", path, "err", err)
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		sc.router.log.Warn("starter rename failed", "provider", sc.router.name, "path", path, "err", err)
		return
	}
	saved = true
}

func (sc *StarterCache) syncWarmLoop(parent context.Context, shouldRun bool) {
	sc.warmMu.Lock()
	if !shouldRun {
		if sc.warmCancel != nil {
			sc.warmCancel()
			sc.warmCancel = nil
		}
		sc.warmMu.Unlock()
		return
	}
	if sc.warmCancel != nil {
		sc.warmMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	sc.warmCancel = cancel
	sc.warmMu.Unlock()

	go func() {
		cfg := sc.getCfg()
		if cfg.StartupDelaySec > 0 {
			timer := time.NewTimer(time.Duration(cfg.StartupDelaySec) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		sc.WarmDue(false, "")
		sc.saveToDisk()
		for {
			cur := sc.getCfg()
			interval := cur.CheckIntervalSec
			if interval <= 0 {
				interval = 30
			}
			tk := time.NewTimer(time.Duration(interval) * time.Second)
			select {
			case <-ctx.Done():
				tk.Stop()
				return
			case <-sc.warmTrigger:
				tk.Stop()
				sc.WarmDue(false, "")
				sc.saveToDisk()
			case <-tk.C:
				sc.WarmDue(false, "")
				sc.saveToDisk()
			}
		}
	}()
}

// OnBackendRecovered marks qualified starters that were previously warmed on backendID
// (or never warmed yet) as needing warm-up and wakes the warm loop.
func (sc *StarterCache) OnBackendRecovered(backendID string) {
	if sc == nil || backendID == "" {
		return
	}
	cfg := sc.getCfg()
	if !cfg.Enabled {
		return
	}
	marked := 0
	sc.mu.Lock()
	for _, e := range sc.entries {
		if !e.Pinned && e.Hits < int64(cfg.MinHits) {
			continue
		}
		if e.LastWarmTarget == backendID || e.LastWarmed.IsZero() {
			e.NeedsWarm = true
			e.LastWarmAttempt = time.Time{}
			if e.LastWarmTarget == backendID {
				e.PendingWarmTarget = backendID
			}
			marked++
		}
	}
	sc.mu.Unlock()
	if marked > 0 {
		sc.router.log.Info("backend recovered, scheduling starter warm-up", "provider", sc.router.name, "backend", backendID, "starters", marked)
		sc.triggerWarm()
	}
}

func (sc *StarterCache) buildWarmupPayload(e *StarterEntry) ([]byte, error) {
	msgs := make([]json.RawMessage, 0, len(e.SystemMsgs)+1)
	msgs = append(msgs, e.SystemMsgs...)
	msgs = append(msgs, json.RawMessage(`{"role":"user","content":"."}`))

	model := e.Model
	if model == "" {
		model = "DeepSeek-V4.1-Flash-1017"
	}
	payload := map[string]any{
		"model":       model,
		"messages":    msgs,
		"max_tokens":  1,
		"temperature": 0,
		"stream":      false,
	}
	if len(e.Tools) > 0 {
		payload["tools"] = e.Tools
	}
	for k, v := range e.ExtraOpts {
		payload[k] = v
	}
	return json.Marshal(payload)
}

func (sc *StarterCache) selectIdleBackendForWarm(estTokens int) *BackendState {
	for _, b := range sc.router.getBackends() {
		if !b.healthy.Load() {
			continue
		}
		if b.activeReqs.Load() != 0 || b.activeHeavy.Load() != 0 {
			continue
		}
		bCfg := b.config()
		if estTokens+64 <= bCfg.MaxSafeInput {
			return b
		}
	}
	return nil
}

// selectIdleBackendForEntry selects an idle backend for entry, preferring
// PendingWarmTarget when set (e.g. after that backend recovered from an outage).
// Returns (backend, deferEntry) where deferEntry is true if the pending target
// exists and is healthy/capable but currently busy, so the caller skips this
// entry for now without falling back to a different backend.
func (sc *StarterCache) selectIdleBackendForEntry(entry *StarterEntry, force bool) (*BackendState, bool) {
	if !force && entry.PendingWarmTarget != "" {
		if target := sc.router.backendByID(entry.PendingWarmTarget); target != nil {
			bCfg := target.config()
			if target.healthy.Load() && entry.EstTokens+64 <= bCfg.MaxSafeInput {
				if target.activeReqs.Load() == 0 && target.activeHeavy.Load() == 0 {
					return target, false
				}
				return nil, true
			}
		}
	}
	return sc.selectIdleBackendForWarm(entry.EstTokens), false
}

type WarmResult struct {
	Hash         string `json:"hash"`
	Backend      string `json:"backend,omitempty"`
	PromptTokens int    `json:"prompt_tokens,omitempty"`
	CachedTokens int    `json:"cached_tokens,omitempty"`
	DurationMs   int64  `json:"duration_ms"`
	Error        string `json:"error,omitempty"`
}

func (sc *StarterCache) WarmDue(force bool, onlyHash string) []WarmResult {
	cfg := sc.getCfg()
	if !cfg.Enabled {
		return nil
	}
	if force {
		sc.warmRunMu.Lock()
	} else if !sc.warmRunMu.TryLock() {
		// Ask the current holder to re-trigger, then retry once: if the holder
		// released in between it may have missed the request, so we run instead.
		sc.warmRerun.Store(true)
		if !sc.warmRunMu.TryLock() {
			return nil
		}
	}
	// Requests made before this point are served by this run's snapshot below,
	// unless the run is limited to one hash.
	if onlyHash == "" {
		sc.warmRerun.Store(false)
	}
	sc.warming.Store(true)
	defer func() {
		sc.warming.Store(false)
		sc.warmRunMu.Unlock()
		if sc.warmRerun.Swap(false) {
			sc.triggerWarm()
		}
	}()

	now := time.Now()
	keepAlive := time.Duration(cfg.KeepAliveSec) * time.Second
	activeWindow := keepAlive * 6
	if activeWindow < 30*time.Minute {
		activeWindow = 30 * time.Minute
	}
	failBackoff := keepAlive
	if failBackoff < 60*time.Second {
		failBackoff = 60 * time.Second
	}

	sc.mu.RLock()
	var due []*StarterEntry
	_, exactOnly := sc.entries[onlyHash] // an exact hash targets only that entry, as in Pin/Delete
	for _, e := range sc.entries {
		if onlyHash != "" && e.Hash != onlyHash && (exactOnly || !strings.HasPrefix(e.Hash, onlyHash)) {
			continue
		}
		if !force && !e.Pinned && e.Hits < int64(cfg.MinHits) {
			continue
		}
		if !force && e.LastWarmErr != "" && !e.LastWarmAttempt.IsZero() && now.Sub(e.LastWarmAttempt) < failBackoff {
			continue
		}
		lastTouch := e.LastWarmed
		if e.LastUsed.After(lastTouch) {
			lastTouch = e.LastUsed
		}
		if !force && !e.NeedsWarm {
			if !lastTouch.IsZero() && now.Sub(lastTouch) < keepAlive {
				continue
			}
			if !e.Pinned && !e.LastUsed.IsZero() && now.Sub(e.LastUsed) > activeWindow {
				continue
			}
		}
		cp := *e
		due = append(due, &cp)
	}
	sc.mu.RUnlock()

	if len(due) == 0 {
		return nil
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].Pinned != due[j].Pinned {
			return due[i].Pinned
		}
		return due[i].Hits > due[j].Hits
	})

	var results []WarmResult
	for idx, entry := range due {
		if idx > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		backend, deferEntry := sc.selectIdleBackendForEntry(entry, force)
		if deferEntry {
			continue
		}
		if backend == nil {
			if force {
				results = append(results, WarmResult{Hash: entry.Hash, Error: "no idle backend available"})
			}
			break
		}
		res := sc.warmOne(entry, backend)
		results = append(results, res)
	}
	return results
}

func (sc *StarterCache) warmOne(entry *StarterEntry, backend *BackendState) WarmResult {
	start := time.Now()
	bCfg, bTarget := backend.snapshot()
	routerTarget := sc.router.getTarget()
	if routerTarget != "local" && normalizeOriginTarget(entry.OriginTarget) != "external" {
		sc.mu.Lock()
		delete(sc.entries, entry.Hash)
		sc.dirty = true
		sc.mu.Unlock()
		sc.saveToDisk()
		sc.totalWarmFails.Add(1)
		sc.router.log.Warn("starter warmup skipped: trust boundary mismatch", "provider", sc.router.name, "hash", entry.Hash[:min(12, len(entry.Hash))], "origin", entry.OriginTarget, "target", routerTarget)
		return WarmResult{Hash: entry.Hash, Backend: bCfg.ID, Error: "starter trust boundary mismatch"}
	}
	payload, err := sc.buildWarmupPayload(entry)
	if err != nil {
		sc.totalWarmFails.Add(1)
		return WarmResult{Hash: entry.Hash, Error: err.Error()}
	}
	// Unfiltered payload of the snapshot being warmed; compared on completion to
	// detect that the entry's content changed while the warm-up was in flight.
	warmedPayload := payload

	ctx, cancel := context.WithTimeout(context.Background(), starterWarmTimeout)
	defer cancel()

	if fn := sc.router.getWarmupFilter(); fn != nil {
		filtered, ferr := fn(ctx, sc.router.name, bCfg.URL, payload)
		if ferr != nil {
			errMsg := ferr.Error()
			sc.totalWarmFails.Add(1)
			sc.mu.Lock()
			if cur, ok := sc.entries[entry.Hash]; ok {
				cur.LastWarmErr = errMsg
				cur.LastWarmAttempt = time.Now()
			}
			sc.mu.Unlock()
			sc.router.log.Warn("starter warmup blocked by redaction policy", "provider", sc.router.name, "hash", entry.Hash[:min(12, len(entry.Hash))], "backend", bCfg.ID, "err", errMsg)
			return WarmResult{Hash: entry.Hash, Backend: bCfg.ID, Error: errMsg}
		}
		payload = filtered
	}

	targetURL := backendChatCompletionsURL(bTarget, bCfg.URL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		sc.totalWarmFails.Add(1)
		return WarmResult{Hash: entry.Hash, Backend: bCfg.ID, Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "dsv41-smart-router-warmer/1.0")
	if apiKey := sc.router.getAPIKey(); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	backend.activeReqs.Add(1)
	resp, err := sc.router.transport.RoundTrip(req)
	var respBody []byte
	var statusCode int
	if err == nil {
		statusCode = resp.StatusCode
		respBody, _ = io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		_ = resp.Body.Close()
	}
	backend.activeReqs.Add(-1)

	durMs := time.Since(start).Milliseconds()
	res := WarmResult{
		Hash:       entry.Hash,
		Backend:    bCfg.ID,
		DurationMs: durMs,
	}

	if err != nil || statusCode < 200 || statusCode >= 300 {
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		} else {
			errMsg = fmt.Sprintf("HTTP %d: %s", statusCode, truncateUTF8(string(respBody), 160))
		}
		res.Error = errMsg
		sc.totalWarmFails.Add(1)
		sc.mu.Lock()
		if cur, ok := sc.entries[entry.Hash]; ok {
			cur.LastWarmErr = errMsg
			cur.LastWarmMs = durMs
			cur.LastWarmAttempt = time.Now()
		}
		sc.mu.Unlock()
		sc.router.log.Warn("starter warm failed", "provider", sc.router.name, "hash", entry.Hash[:min(12, len(entry.Hash))], "backend", bCfg.ID, "ms", durMs, "err", errMsg)
		return res
	}

	promptToks, cachedToks := extractUsageFromTail(respBody)
	res.PromptTokens = promptToks
	res.CachedTokens = cachedToks
	now := time.Now()
	sc.totalWarms.Add(1)
	if promptToks > 0 && cachedToks*2 >= promptToks {
		sc.totalWarmHits.Add(1)
	}
	sc.lastWarmAt.Store(now)

	stale := false
	sc.mu.Lock()
	if cur, ok := sc.entries[entry.Hash]; ok {
		// Only mark the entry warmed if what was warmed is still its content. A
		// concurrent Observe (LCP shrink / merge) may have rewritten it meanwhile;
		// then keep NeedsWarm (and the zeroed LastWarmed) so the new prefix is
		// warmed by the next run, and keep EstTokens of the new content.
		if curPayload, cerr := sc.buildWarmupPayload(cur); cerr != nil || !bytes.Equal(curPayload, warmedPayload) {
			stale = true
		}
		if !stale {
			cur.LastWarmed = now
			cur.NeedsWarm = false
			cur.PendingWarmTarget = ""
			if promptToks > 16 {
				cur.EstTokens = promptToks - 10
			}
		}
		cur.LastWarmAttempt = now
		cur.LastWarmTarget = bCfg.ID
		cur.LastWarmPrompt = promptToks
		cur.LastWarmCached = cachedToks
		cur.LastWarmMs = durMs
		cur.LastWarmErr = ""
		sc.dirty = true
	}
	sc.mu.Unlock()
	if stale {
		sc.router.log.Info("starter content changed during warm-up; keeping it due", "provider", sc.router.name, "hash", entry.Hash[:min(12, len(entry.Hash))], "backend", bCfg.ID)
		sc.triggerWarm()
	}

	if !entry.LCPShrunk && len(entry.SystemMsgs) > 0 {
		prefixTokens := entry.EstTokens
		if promptToks > 16 {
			prefixTokens = promptToks - 10
		}
		sc.router.seedWarmedPrefix(entry.Tools, entry.SystemMsgs, prefixTokens, bCfg.ID)
	}

	sc.router.log.Info("starter warmed", "provider", sc.router.name, "hash", entry.Hash[:min(12, len(entry.Hash))], "backend", bCfg.ID, "client", entry.ClientHint, "prompt", promptToks, "cached", cachedToks, "ms", durMs)
	return res
}

func (sc *StarterCache) Summary() map[string]any {
	cfg := sc.getCfg()
	sc.mu.RLock()
	tracked := len(sc.entries)
	qualified := 0
	pinned := 0
	for _, e := range sc.entries {
		if e.Pinned {
			pinned++
			qualified++
		} else if e.Hits >= int64(cfg.MinHits) {
			qualified++
		}
	}
	sc.mu.RUnlock()

	lastWarm := ""
	if v, ok := sc.lastWarmAt.Load().(time.Time); ok && !v.IsZero() {
		lastWarm = v.Format(time.RFC3339)
	}
	return map[string]any{
		"enabled":            cfg.Enabled,
		"canonicalize_tools": cfg.CanonicalizeTools,
		"tools_reordered":    sc.toolsReordered.Load(),
		"total_deduped":      sc.totalDeduped.Load(),
		"tracked":            tracked,
		"active_warm_set":    qualified,
		"pinned":             pinned,
		"warming_now":        sc.warming.Load(),
		"keepalive_sec":      cfg.KeepAliveSec,
		"min_hits":           cfg.MinHits,
		"min_tokens":         cfg.MinTokens,
		"total_warms":        sc.totalWarms.Load(),
		"total_warm_hits":    sc.totalWarmHits.Load(),
		"total_warm_fails":   sc.totalWarmFails.Load(),
		"last_warm_at":       lastWarm,
	}
}

// List returns sanitized starter entries (with short 120-char preview instead of full prompt text).
func (sc *StarterCache) List() []StarterView {
	cfg := sc.getCfg()
	sc.mu.RLock()
	items := make([]StarterView, 0, len(sc.entries))
	for _, e := range sc.entries {
		preview := ""
		if len(e.SystemMsgs) > 0 {
			preview = strings.ReplaceAll(extractMessagePlainText(e.SystemMsgs[0]), "\n", " ")
			if len(preview) > 120 {
				preview = truncateUTF8(preview, 120) + "..."
			}
		}
		lw := ""
		if !e.LastWarmed.IsZero() {
			lw = e.LastWarmed.Format(time.RFC3339)
		}
		items = append(items, StarterView{
			Hash:           e.Hash,
			Label:          e.Label,
			Model:          e.Model,
			ClientHint:     e.ClientHint,
			ToolsCount:     e.ToolsCount,
			EstTokens:      e.EstTokens,
			Hits:           e.Hits,
			Pinned:         e.Pinned,
			Qualified:      e.Pinned || e.Hits >= int64(cfg.MinHits),
			LCPShrunk:      e.LCPShrunk,
			SystemPreview:  preview,
			FirstSeen:      e.FirstSeen.Format(time.RFC3339),
			LastSeen:       e.LastSeen.Format(time.RFC3339),
			LastWarmed:     lw,
			LastWarmTarget: e.LastWarmTarget,
			LastWarmPrompt: e.LastWarmPrompt,
			LastWarmCached: e.LastWarmCached,
			LastWarmMs:     e.LastWarmMs,
			LastWarmErr:    e.LastWarmErr,
		})
	}
	sc.mu.RUnlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].Pinned != items[j].Pinned {
			return items[i].Pinned
		}
		return items[i].Hits > items[j].Hits
	})
	return items
}

// lookupHashLocked resolves an admin-supplied hash: an exact key wins; otherwise
// the smallest key having hash as a prefix (deterministic, unlike map order).
// Caller holds sc.mu.
func (sc *StarterCache) lookupHashLocked(hash string) (string, *StarterEntry) {
	if e, ok := sc.entries[hash]; ok {
		return hash, e
	}
	best := ""
	for k := range sc.entries {
		if strings.HasPrefix(k, hash) && (best == "" || k < best) {
			best = k
		}
	}
	if best == "" {
		return "", nil
	}
	return best, sc.entries[best]
}

// Pin updates pinned status (and optional label) on a tracked starter matched by exact or prefix hash.
func (sc *StarterCache) Pin(hash string, pinned bool, label string) (StarterView, error) {
	if strings.TrimSpace(hash) == "" {
		return StarterView{}, ErrStarterNotFound
	}
	cfg := sc.getCfg()
	sc.mu.Lock()
	var matched *StarterEntry
	triggerWarm := false
	if _, e := sc.lookupHashLocked(hash); e != nil {
		e.Pinned = pinned
		if pinned && e.LastWarmed.IsZero() {
			e.NeedsWarm = true
			e.LastWarmAttempt = time.Time{}
			triggerWarm = true
		}
		if label != "" {
			e.Label = label
		}
		sc.dirty = true
		matched = e
	}
	var out StarterView
	if matched != nil {
		out = StarterView{
			Hash:      matched.Hash,
			Label:     matched.Label,
			Model:     matched.Model,
			Hits:      matched.Hits,
			Pinned:    matched.Pinned,
			Qualified: matched.Pinned || matched.Hits >= int64(cfg.MinHits),
			EstTokens: matched.EstTokens,
		}
	}
	sc.mu.Unlock()
	if matched == nil {
		return StarterView{}, ErrStarterNotFound
	}
	sc.saveToDisk()
	if triggerWarm {
		sc.triggerWarm()
	}
	return out, nil
}

// Delete removes a tracked starter matched by exact or prefix hash.
func (sc *StarterCache) Delete(hash string) (string, error) {
	if strings.TrimSpace(hash) == "" {
		return "", ErrStarterNotFound
	}
	sc.mu.Lock()
	deleted := ""
	if k, _ := sc.lookupHashLocked(hash); k != "" {
		delete(sc.entries, k)
		deleted = k
		sc.dirty = true
	}
	sc.mu.Unlock()
	if deleted == "" {
		return "", ErrStarterNotFound
	}
	sc.saveToDisk()
	return deleted, nil
}

// Warm forces immediate warm-up of one or all eligible starters.
func (sc *StarterCache) Warm(hash string, force bool) []WarmResult {
	results := sc.WarmDue(force, hash)
	sc.saveToDisk()
	return results
}
