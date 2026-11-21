package acp

import (
	"container/list"
	"strings"
)

// DocFeatures are the per-doc derived features memoized across search calls
// (kernel/src/search/doc-cache.ts DocFeatures).
type DocFeatures struct {
	// TF holds stemmed term frequencies (BM25 channel).
	TF map[string]int
	// Len is the total term count (BM25 length normalization).
	Len int
	// Lower is the lower-cased text (substring + fuzzy channels).
	Lower string
	// Grams holds the unique char bigrams of Lower (fuzzy channel).
	Grams map[string]struct{}
}

// DocCacheStats is the cache occupancy docCacheInfo() reports.
type DocCacheStats struct {
	Entries int `json:"entries"`
	Chars   int `json:"chars"`
}

const defaultDocCacheCapChars = 8 * 1024 * 1024

// The doc cache is module-global, exactly like upstream: setDocCacheCap sets
// process-wide state shared by every acp-kernel consumer in the process, and the
// kernel assumes a single event loop (no locking).
type docCacheEntry struct {
	text     string
	features DocFeatures
}

var (
	docCacheList  = list.New()
	docCacheIndex = make(map[string]*list.Element)
	docCacheCap   = defaultDocCacheCapChars
	docCacheChars = 0
)

func buildDocFeatures(text string) DocFeatures {
	tf := TFMap(text, true)
	length := 0
	for _, count := range tf {
		length += count
	}
	lower := strings.ToLower(text)
	grams := make(map[string]struct{})
	for _, gram := range CharBigrams(lower) {
		grams[gram] = struct{}{}
	}
	return DocFeatures{TF: tf, Len: length, Lower: lower, Grams: grams}
}

// ComputeDocFeatures mirrors docFeatures(): the memoized derived features for a
// doc text, with LRU eviction bounded by total cached SOURCE CHARS (UTF-16
// units, i.e. JavaScript's text.length). A hit re-inserts the doc at the tail so
// the docs a host keeps re-touching are retained.
//
// The Go name is ComputeDocFeatures because the DocFeatures type already owns
// the upstream value name.
func ComputeDocFeatures(text string) DocFeatures {
	if element, ok := docCacheIndex[text]; ok {
		docCacheList.MoveToBack(element)
		return element.Value.(*docCacheEntry).features
	}
	features := buildDocFeatures(text)
	chars := utf16Units(text)
	if chars > 0 && chars <= docCacheCap {
		for docCacheChars+chars > docCacheCap && docCacheList.Len() > 0 {
			evictDocCacheHead()
		}
		element := docCacheList.PushBack(&docCacheEntry{text: text, features: features})
		docCacheIndex[text] = element
		docCacheChars += chars
	}
	return features
}

func evictDocCacheHead() {
	element := docCacheList.Front()
	if element == nil {
		return
	}
	entry := element.Value.(*docCacheEntry)
	docCacheChars -= utf16Units(entry.text)
	delete(docCacheIndex, entry.text)
	docCacheList.Remove(element)
}

// ClearDocFeatures drops all cached features (e.g. on session shutdown/switch).
func ClearDocFeatures() {
	docCacheList.Init()
	docCacheIndex = make(map[string]*list.Element)
	docCacheChars = 0
}

// SetDocCacheCap sets the cache cap in source chars. Docs larger than the cap are
// never cached. Pass a value >= the corpus size to cache the whole corpus — a
// single-session host then avoids re-tokenizing on every call. Upstream also
// accepts Infinity; Go callers can pass math.MaxInt.
func SetDocCacheCap(chars int) {
	docCacheCap = chars
	if docCacheCap < 1 {
		docCacheCap = 1
	}
	for docCacheChars > docCacheCap && docCacheList.Len() > 0 {
		evictDocCacheHead()
	}
}

// DocCacheInfo reports cache occupancy — for diagnostics.
func DocCacheInfo() DocCacheStats {
	return DocCacheStats{Entries: docCacheList.Len(), Chars: docCacheChars}
}
