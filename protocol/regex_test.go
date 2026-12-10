package protocol

import (
	"fmt"
	"sync"
	"testing"
)

func TestRegexCacheValidInvalidAndEviction(t *testing.T) {
	if !MatchPattern(`^git\s+push`, "git push origin main") {
		t.Fatal("expected valid pattern to match")
	}
	if MatchPattern(`[unclosed`, "anything") {
		t.Fatal("expected invalid pattern not to match")
	}
	if re, ok := CompileRegexCached(`[unclosed`); ok || re != nil {
		t.Fatal("expected cached invalid pattern to stay false")
	}
	matched, ok := MatchAnyPattern([]string{`[bad`, `^Bash\b`, `^Read\b`}, "Bash {\"command\":\"ls\"}")
	if !ok || matched != `^Bash\b` {
		t.Fatalf("MatchAnyPattern = (%q, %v), want ^Bash\\b", matched, ok)
	}

	c := &regexCache{entries: make(map[string]cachedRegex)}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < maxCachedRegexPatterns+200; i++ {
				pat := fmt.Sprintf(`^item_%d_%d$`, id, i)
				re, ok := c.get(pat)
				if !ok || !re.MatchString(fmt.Sprintf("item_%d_%d", id, i)) {
					t.Errorf("failed compiled match for %s", pat)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	c.mu.RLock()
	size := len(c.entries)
	c.mu.RUnlock()
	if size > maxCachedRegexPatterns {
		t.Fatalf("regex cache exceeded bound: %d > %d", size, maxCachedRegexPatterns)
	}
}
