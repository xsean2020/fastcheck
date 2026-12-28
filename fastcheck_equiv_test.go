package fastcheck

import (
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode"
)

type bruteMatch struct {
	start int
	len   int
	word  string
}

// bruteForce 按规范化文本上的所有子串出现位置给出参考结果，顺序为 start 升序、长度升序。
func bruteForce(words, whitelist []string, text string, ignoreCase bool, skip func(rune) bool) []bruteMatch {
	upper := text
	if ignoreCase {
		upper = strings.ToUpper(text)
	}
	// 记录非 skip 字符及其在原文中的下标。
	var norm []rune
	for _, r := range []rune(upper) {
		if skip != nil && skip(r) {
			continue
		}
		norm = append(norm, r)
	}
	wl := make(map[string]struct{}, len(whitelist))
	for _, w := range whitelist {
		if ignoreCase {
			w = strings.ToUpper(w)
		}
		wl[string([]rune(w))] = struct{}{}
	}
	var out []bruteMatch
	for _, w := range words {
		if ignoreCase {
			w = strings.ToUpper(w)
		}
		w = string([]rune(w))
		if _, blocked := wl[w]; blocked {
			continue
		}
		wr := []rune(w)
		for s := 0; s+len(wr) <= len(norm); s++ {
			ok := true
			for k := range wr {
				if norm[s+k] != wr[k] {
					ok = false
					break
				}
			}
			if ok {
				out = append(out, bruteMatch{start: s, len: len(wr), word: w})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].start != out[j].start {
			return out[i].start < out[j].start
		}
		return out[i].len < out[j].len
	})
	return out
}

func TestACMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	alphabet := []rune("abc操啦萨😀★ ")
	buildText := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteRune(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	skipFns := []func(rune) bool{nil, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) }}

	for iter := 0; iter < 500; iter++ {
		ignoreCase := rng.Intn(2) == 0
		nWords := 1 + rng.Intn(10)
		wordSet := map[string]bool{}
		var words []string
		for i := 0; i < nWords; i++ {
			w := buildText(1 + rng.Intn(5))
			if strings.TrimSpace(w) == "" {
				continue
			}
			if wordSet[w] {
				continue
			}
			wordSet[w] = true
			words = append(words, w)
		}
		if len(words) == 0 {
			continue
		}
		var whitelist []string
		if rng.Intn(3) == 0 {
			whitelist = append(whitelist, words[rng.Intn(len(words))])
		}
		fc := NewFastCheck(ignoreCase)
		for _, w := range words {
			if !fc.AddWord(w) {
				t.Fatalf("AddWord(%q) returned false", w)
			}
		}
		fc.AddWhitelist(whitelist...)
		text := buildText(rng.Intn(16))
		skip := skipFns[rng.Intn(len(skipFns))]

		want := bruteForce(words, whitelist, text, ignoreCase, skip)
		// Find 输出原文大小写版本；按匹配位置排序后与暴力结果一致。
		gotFind := fc.Find(text, skip)
		wantFind := make([]string, 0, len(want))
		upperRunes := []rune(text)
		if ignoreCase {
			upperRunes = []rune(strings.ToUpper(text))
		}
		origRunes := []rune(text)
		var nonSkipIdx []int
		for i, r := range upperRunes {
			if skip != nil && skip(r) {
				continue
			}
			nonSkipIdx = append(nonSkipIdx, i)
		}
		for _, m := range want {
			var b strings.Builder
			for k := 0; k < m.len; k++ {
				b.WriteRune(origRunes[nonSkipIdx[m.start+k]])
			}
			wantFind = append(wantFind, b.String())
		}
		if len(gotFind) != len(wantFind) {
			t.Fatalf("iter=%d Find(%q) = %v, want %v (words=%q whitelist=%q skip=%v case=%v)",
				iter, text, gotFind, wantFind, words, whitelist, skip != nil, ignoreCase)
		}
		for i := range wantFind {
			if gotFind[i] != wantFind[i] {
				t.Fatalf("iter=%d Find(%q)[%d] = %q, want %q (words=%q whitelist=%q skip=%v case=%v)",
					iter, text, i, gotFind[i], wantFind[i], words, whitelist, skip != nil, ignoreCase)
			}
		}

		// HasWord 返回最早 start、同 start 最短长度的命中词规范形式。
		gotHit, gotOK := fc.HasWord(text, skip)
		if len(want) == 0 {
			if gotOK || gotHit != "" {
				t.Fatalf("iter=%d HasWord(%q) = (%q,%v), want no match", iter, text, gotHit, gotOK)
			}
		} else {
			wantHit := want[0].word
			if !gotOK || gotHit != wantHit {
				t.Fatalf("iter=%d HasWord(%q) = (%q,%v), want (%q,true)", iter, text, gotHit, gotOK, wantHit)
			}
		}

		// Replace 只替换命中的非 skip 字符，skip 字符保持原样。
		gotRep := fc.Replace(text, '*', skip)
		wantRunes := append([]rune(nil), []rune(text)...)
		for _, m := range want {
			for k := 0; k < m.len; k++ {
				if idx := nonSkipIdx[m.start+k]; idx < len(wantRunes) {
					wantRunes[idx] = '*'
				}
			}
		}
		if gotRep != string(wantRunes) {
			t.Fatalf("iter=%d Replace(%q) = %q, want %q (words=%q whitelist=%q skip=%v case=%v)",
				iter, text, gotRep, string(wantRunes), words, whitelist, skip != nil, ignoreCase)
		}
	}
}

// 构建后继续 AddWord、AddWhitelist 必须对新查询生效（自动重建/实时生效）。
func TestACIncrementalUpdatesAfterBuild(t *testing.T) {
	c := NewFastCheck(true)
	c.AddWord("abc")
	if _, ok := c.HasWord("abc", nil); !ok {
		t.Fatal("abc should match")
	}
	c.AddWord("xyz")
	if hit, ok := c.HasWord("xyz", nil); !ok || hit != "XYZ" {
		t.Fatalf("incremental AddWord after build missed: (%q,%v)", hit, ok)
	}
	c.AddWhitelist("ABC")
	if hit, ok := c.HasWord("abc", nil); ok {
		t.Fatalf("whitelisted word after build matched: %q", hit)
	}
	if hit, ok := c.HasWord("xyz", nil); !ok || hit != "XYZ" {
		t.Fatalf("other word should still match: (%q,%v)", hit, ok)
	}
}

// 并发查询 + 缓冲区池复用后，结果必须互相隔离，不能出现共享底层数组污染。
func TestConcurrentQueriesAndBufferIsolation(t *testing.T) {
	c := NewFastCheck(true)
	for _, w := range []string{"ab", "abc", "操", "😀"} {
		c.AddWord(w)
	}
	text := "xx abc 操 😀 ab yy"
	wantRep := c.Replace(text, '*', nil)
	wantFind := c.Find(text, nil)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				if _, ok := c.HasWord(text, nil); !ok {
					t.Errorf("HasWord missed")
					return
				}
				if got := c.Replace(text, '*', nil); got != wantRep {
					t.Errorf("Replace=%q want %q", got, wantRep)
					return
				}
				got := c.Find(text, nil)
				if len(got) != len(wantFind) {
					t.Errorf("Find len=%d want %d", len(got), len(wantFind))
					return
				}
			}
		}()
	}
	wg.Wait()
}

// 超过 Pool 容量上限的超长文本走非池化路径，结果正确且不 panic。
func TestLongInputBypassPool(t *testing.T) {
	c := NewFastCheck(true)
	c.AddWord("操")
	text := strings.Repeat("正", maxPooledBufCap+100) + "操"
	hit, ok := c.HasWord(text, nil)
	if !ok || hit != "操" {
		t.Fatalf("HasWord long input = (%q,%v)", hit, ok)
	}
	rep := c.Replace(text, '*', nil)
	if !strings.HasSuffix(rep, "*") || strings.Count(rep, "*") != 1 {
		t.Fatalf("Replace long input unexpected suffix/count")
	}
}
