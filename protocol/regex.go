package protocol

import (
	"regexp"
	"sync"
)

const maxCachedRegexPatterns = 2048

type cachedRegex struct {
	re *regexp.Regexp // nil when the pattern failed to compile
}

type regexCache struct {
	mu      sync.RWMutex
	entries map[string]cachedRegex
	order   []string
}

var globalRegexCache = &regexCache{
	entries: make(map[string]cachedRegex, 64),
}

// CompileRegexCached compiles pattern once and caches the result (including
// invalid-pattern failures) in a bounded concurrency-safe cache.
func CompileRegexCached(pattern string) (*regexp.Regexp, bool) {
	return globalRegexCache.get(pattern)
}

// MatchPattern reports whether haystack matches the regular expression pattern.
// Invalid patterns never match.
func MatchPattern(pattern, haystack string) bool {
	re, ok := globalRegexCache.get(pattern)
	return ok && re.MatchString(haystack)
}

// MatchAnyPattern returns the first pattern in patterns matching haystack.
// Invalid patterns are ignored.
func MatchAnyPattern(patterns []string, haystack string) (string, bool) {
	for _, p := range patterns {
		if MatchPattern(p, haystack) {
			return p, true
		}
	}
	return "", false
}

func (c *regexCache) get(pattern string) (*regexp.Regexp, bool) {
	c.mu.RLock()
	entry, ok := c.entries[pattern]
	c.mu.RUnlock()
	if ok {
		return entry.re, entry.re != nil
	}

	compiled, err := regexp.Compile(pattern)
	if err != nil {
		compiled = nil
	}

	c.mu.Lock()
	if existing, exists := c.entries[pattern]; exists {
		c.mu.Unlock()
		return existing.re, existing.re != nil
	}
	if len(c.entries) >= maxCachedRegexPatterns && len(c.order) > 0 {
		evictCount := maxCachedRegexPatterns / 4
		if evictCount < 1 {
			evictCount = 1
		}
		if evictCount > len(c.order) {
			evictCount = len(c.order)
		}
		for _, old := range c.order[:evictCount] {
			delete(c.entries, old)
		}
		remaining := make([]string, len(c.order)-evictCount)
		copy(remaining, c.order[evictCount:])
		c.order = remaining
	}
	c.entries[pattern] = cachedRegex{re: compiled}
	c.order = append(c.order, pattern)
	c.mu.Unlock()
	return compiled, compiled != nil
}
