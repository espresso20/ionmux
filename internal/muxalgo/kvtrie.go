package muxalgo

import (
	"fmt"
	"math"
	"strings"
	"sync"
)

// PrefixSegment is one fixed-granularity hashed slice of a prompt prefix used
// to mirror local inference engine (MLX / vLLM / SGLang / llama.cpp) KV caches.
type PrefixSegment struct {
	Hash   uint64
	Tokens int
}

type kvTrieNode struct {
	tokens   int
	refCount int
	children map[uint64]*kvTrieNode
}

type kvSlot struct {
	segs []PrefixSegment
}

type workerKVCache struct {
	maxSlots     int
	maxTokens    int
	root         *kvTrieNode
	slots        []*kvSlot // oldest at index 0, MRU at len-1
	uniqueTokens int
}

// ShadowKVCache maintains an in-memory per-worker Prefix Radix Trie + LRU slot
// eviction model mirroring the prompt KV cache of local inference engines.
// Because ionmux proxies every prompt, it can estimate in ~100ns which local
// worker currently holds a prompt's prefix hot in VRAM and how many milliseconds
// of prefill will be saved.
type ShadowKVCache struct {
	mu           sync.RWMutex
	defaultSlots int
	defaultToks  int
	workers      map[string]*workerKVCache
}

// NewShadowKVCache creates a shadow KV-cache tracker sized for the host's
// prompt cache capacity (e.g. compact: 2 slots / 16k tokens, workstation: 4 / 64k).
func NewShadowKVCache(defaultSlots, defaultMaxTokens int) *ShadowKVCache {
	if defaultSlots <= 0 {
		defaultSlots = 2
	}
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = 16384
	}
	return &ShadowKVCache{
		defaultSlots: defaultSlots,
		defaultToks:  defaultMaxTokens,
		workers:      make(map[string]*workerKVCache),
	}
}

func (c *ShadowKVCache) ensureWorkerLocked(workerID string) *workerKVCache {
	w, ok := c.workers[workerID]
	if !ok {
		w = &workerKVCache{
			maxSlots:  c.defaultSlots,
			maxTokens: c.defaultToks,
			root:      &kvTrieNode{},
		}
		c.workers[workerID] = w
	}
	return w
}

// BuildPrefixSegments slices (sysPrompt, userPromptPrefix) into deterministic
// 512-byte hashed PrefixSegments up to any tail marker (Zone 2 focused blocks
// or task prompt). Any file edit automatically diverges at the exact segment
// offset where the file changed, mirroring real KV caches.
func BuildPrefixSegments(sysPrompt, userPrompt string) []PrefixSegment {
	return BuildTurnPrefixSegments("", sysPrompt, nil, userPrompt)
}

// BuildTurnPrefixSegments builds model- and history-aware PrefixSegments so
// same-pool model swaps (e.g. DeepSeek-R1 vs Qwen-7B) and multi-turn threads
// never cross-contaminate single-turn headless file KV prefixes.
func BuildTurnPrefixSegments(model, sysPrompt string, priorMessages []string, lastUser string) []PrefixSegment {
	prefixText := extractStablePrefixText(lastUser)
	const chunkBytes = 512
	estSegs := 2 + len(priorMessages) + (len(prefixText)+chunkBytes-1)/chunkBytes
	if estSegs > 128 {
		estSegs = 128
	}
	segs := make([]PrefixSegment, 0, estSegs)

	if m := strings.TrimSpace(model); m != "" {
		segs = append(segs, PrefixSegment{
			Hash:   fnv64aTag("MDL:", strings.ToLower(m)),
			Tokens: 1,
		})
	}
	if len(sysPrompt) > 0 && len(segs) < 128 {
		segs = append(segs, PrefixSegment{
			Hash:   fnv64aTag("SYS:", sysPrompt),
			Tokens: max(1, len(sysPrompt)/4),
		})
	}
	for _, msg := range priorMessages {
		if len(segs) >= 128 {
			break
		}
		segs = append(segs, PrefixSegment{
			Hash:   fnv64aTag("HIST:", msg),
			Tokens: max(1, len(msg)/4),
		})
	}
	for off := 0; off < len(prefixText) && len(segs) < 128; off += chunkBytes {
		end := off + chunkBytes
		if end > len(prefixText) {
			end = len(prefixText)
		}
		chunk := prefixText[off:end]
		segs = append(segs, PrefixSegment{
			Hash:   fnv64aTag("PFX:", chunk),
			Tokens: max(1, len(chunk)/4),
		})
	}
	return segs
}

// BuildAffinityKey computes a compact, deterministic KV-affinity key and prefix
// token estimate for the frozen Zone-1 prefix of a local turn.
func BuildAffinityKey(sysPrompt, userPrompt string) (key string, prefixTokens int) {
	return BuildTurnAffinityKey("", sysPrompt, nil, userPrompt)
}

// BuildTurnAffinityKey includes model identity and prior thread history so
// multi-turn chats and model swaps on the same pool stay isolated in the
// SwarmGovernor affinity queue.
func BuildTurnAffinityKey(model, sysPrompt string, priorMessages []string, lastUser string) (key string, prefixTokens int) {
	prefixText := extractStablePrefixText(lastUser)
	priorBytes := 0
	for _, m := range priorMessages {
		priorBytes += len(m)
	}
	if len(prefixText)+priorBytes < 128 {
		return "", 0
	}
	h := fnv64aTag("MDL:", strings.ToLower(strings.TrimSpace(model)))
	h ^= fnv64aTag("SYS:", sysPrompt) * 0x9e3779b97f4a7c15
	for _, m := range priorMessages {
		h = splitMix64(h ^ fnv64aTag("HIST:", m))
	}
	h ^= fnv64aTag("Z1:", prefixText) * 0xbf58476d1ce4e5b9
	h = splitMix64(h)
	return fmt.Sprintf("kv:%016x", h), (len(sysPrompt) + priorBytes + len(prefixText)) / 4
}

func extractStablePrefixText(userPrompt string) string {
	// Stop at the earliest dynamic tail marker so Zone 2 focused blocks and
	// per-turn task instructions never fragment the prefix key.
	cut := len(userPrompt)
	for _, marker := range []string{
		"\n--- FOCUSED BLOCKS:",
		"\n--- TASK ---\n",
	} {
		if idx := strings.Index(userPrompt, marker); idx >= 0 && idx < cut {
			cut = idx
		}
	}
	prefix := userPrompt[:cut]
	// For non-file conversational prompts without markers, cap prefix fingerprinting
	// to the leading 2 KiB so long freeform prompts don't over-hash.
	if cut == len(userPrompt) && len(prefix) > 2048 {
		prefix = prefix[:2048]
	}
	return prefix
}

func fnv64aTag(prefix, s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(prefix); i++ {
		h ^= uint64(prefix[i])
		h *= 1099511628211
	}
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// Record inserts or refreshes segs in workerID's shadow LRU KV cache and prunes
// evicted sequences from the prefix trie so memory remains strictly O(maxSlots).
// Strict-prefix hits promote the longest covering slot to MRU without allocating
// duplicate overlapping slots or evicting unrelated hot prefixes.
func (c *ShadowKVCache) Record(workerID string, segs []PrefixSegment) {
	if workerID == "" || len(segs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ensureWorkerLocked(workerID)

	// 1. If incoming segs is already covered by an existing slot (equal or strict prefix),
	// promote the longest covering slot to MRU without allocating a duplicate slot.
	bestCoverIdx := -1
	for idx, sl := range w.slots {
		if segmentsPrefixEqual(segs, sl.segs) {
			if bestCoverIdx < 0 || len(sl.segs) > len(w.slots[bestCoverIdx].segs) {
				bestCoverIdx = idx
			}
		}
	}
	if bestCoverIdx >= 0 {
		sl := w.slots[bestCoverIdx]
		copy(w.slots[bestCoverIdx:], w.slots[bestCoverIdx+1:])
		w.slots[len(w.slots)-1] = sl
		return
	}

	// 2. Otherwise if existing slot(s) are strict prefixes of segs, extend the
	// longest matching prefix slot in place and promote to MRU.
	bestExtIdx := -1
	for idx, sl := range w.slots {
		if segmentsPrefixEqual(sl.segs, segs) {
			if bestExtIdx < 0 || len(sl.segs) > len(w.slots[bestExtIdx].segs) {
				bestExtIdx = idx
			}
		}
	}
	if bestExtIdx >= 0 {
		sl := w.slots[bestExtIdx]
		removeTrieSeq(w, sl.segs)
		copied := make([]PrefixSegment, len(segs))
		copy(copied, segs)
		insertTrieSeq(w, copied)
		sl.segs = copied
		copy(w.slots[bestExtIdx:], w.slots[bestExtIdx+1:])
		w.slots[len(w.slots)-1] = sl
		c.evictLocked(w)
		return
	}

	copied := make([]PrefixSegment, len(segs))
	copy(copied, segs)
	insertTrieSeq(w, copied)
	w.slots = append(w.slots, &kvSlot{segs: copied})
	c.evictLocked(w)
}

func (c *ShadowKVCache) evictLocked(w *workerKVCache) {
	for len(w.slots) > 1 && (len(w.slots) > w.maxSlots || w.uniqueTokens > w.maxTokens) {
		victim := w.slots[0]
		removeTrieSeq(w, victim.segs)
		copy(w.slots, w.slots[1:])
		w.slots[len(w.slots)-1] = nil
		w.slots = w.slots[:len(w.slots)-1]
	}
}

// MatchedTokens walks workerID's shadow prefix trie and returns the exact number
// of leading tokens currently predicted hot in VRAM for segs.
func (c *ShadowKVCache) MatchedTokens(workerID string, segs []PrefixSegment) int {
	if workerID == "" || len(segs) == 0 {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	w, ok := c.workers[workerID]
	if !ok || w.root == nil {
		return 0
	}
	cur := w.root
	matched := 0
	for _, seg := range segs {
		if cur.children == nil {
			break
		}
		nxt, exists := cur.children[seg.Hash]
		if !exists || nxt.refCount <= 0 {
			break
		}
		matched += nxt.tokens
		cur = nxt
	}
	return matched
}

// SavedPrefillMs converts matched hot prefix tokens into estimated saved prefill
// milliseconds on workerID given prefillTokPerSec (defaults to 400 tok/s).
func (c *ShadowKVCache) SavedPrefillMs(workerID string, segs []PrefixSegment, prefillTokPerSec float64) float64 {
	matched := c.MatchedTokens(workerID, segs)
	if matched <= 0 {
		return 0
	}
	if !(prefillTokPerSec >= 50) || math.IsInf(prefillTokPerSec, 0) {
		prefillTokPerSec = 400.0
	}
	return (float64(matched) / prefillTokPerSec) * 1000.0
}

// PickBestWithKV extends AdaptiveRouter.PickBest by discounting each candidate
// worker's predicted latency by its live ShadowKVCache prefill savings.
func (c *ShadowKVCache) PickBestWithKV(router *AdaptiveRouter, candidates []string, expectedOutTokens int, segs []PrefixSegment, prefillTokPerSec float64) string {
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	bestID := candidates[0]
	bestScore := math.MaxFloat64
	for _, id := range candidates {
		baseMs := 350.0
		if router != nil {
			baseMs = router.PredictMs(id, expectedOutTokens)
		}
		savedMs := c.SavedPrefillMs(id, segs, prefillTokPerSec)
		// Cap discount to prevent overloading a heavily queued worker indefinitely.
		eff := baseMs - math.Min(savedMs, 4000.0)
		if eff < bestScore {
			bestScore = eff
			bestID = id
		}
	}
	return bestID
}

func insertTrieSeq(w *workerKVCache, segs []PrefixSegment) {
	cur := w.root
	for _, seg := range segs {
		toks := max(1, seg.Tokens)
		if cur.children == nil {
			cur.children = make(map[uint64]*kvTrieNode, 2)
		}
		nxt, ok := cur.children[seg.Hash]
		if !ok {
			nxt = &kvTrieNode{tokens: toks}
			cur.children[seg.Hash] = nxt
			w.uniqueTokens += toks
		}
		nxt.refCount++
		cur = nxt
	}
}

func removeTrieSeq(w *workerKVCache, segs []PrefixSegment) {
	type step struct {
		parent *kvTrieNode
		hash   uint64
		child  *kvTrieNode
	}
	path := make([]step, 0, len(segs))
	cur := w.root
	for _, seg := range segs {
		if cur.children == nil {
			break
		}
		nxt, ok := cur.children[seg.Hash]
		if !ok {
			break
		}
		path = append(path, step{parent: cur, hash: seg.Hash, child: nxt})
		cur = nxt
	}
	for i := len(path) - 1; i >= 0; i-- {
		st := path[i]
		st.child.refCount--
		if st.child.refCount <= 0 {
			w.uniqueTokens -= st.child.tokens
			if w.uniqueTokens < 0 {
				w.uniqueTokens = 0
			}
			delete(st.parent.children, st.hash)
		}
	}
}

func segmentsPrefixEqual(a, b []PrefixSegment) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i].Hash != b[i].Hash {
			return false
		}
	}
	return true
}
