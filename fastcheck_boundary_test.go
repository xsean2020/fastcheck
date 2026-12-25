package fastcheck

import (
	"strings"
	"testing"
	"unicode"
)

func skipSpacePunct(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r)
}

func allSkip(rune) bool { return true }

func noSkip(rune) bool { return false }

// 空文本、无词库、nil/全跳过 skip 等边界输入不应 panic。
func TestBoundaryEmptyAndNilSkip(t *testing.T) {
	empty := NewFastCheck(true)
	withWords := NewFastCheck(true)
	for _, w := range []string{"a", "操", "ab", "2 girls 1 cup", "★"} {
		withWords.AddWord(w)
	}
	skips := []struct {
		name string
		fn   func(rune) bool
	}{
		{"nil", nil},
		{"all", allSkip},
		{"none", noSkip},
		{"space_punct", skipSpacePunct},
	}
	for _, fc := range []*FastCheck{empty, withWords} {
		for _, s := range skips {
			if got := fc.Find("", s.fn); len(got) != 0 {
				t.Fatalf("Find(empty, %s) = %v, want nil/empty", s.name, got)
			}
			if got, ok := fc.HasWord("", s.fn); ok || got != "" {
				t.Fatalf("HasWord(empty, %s) = (%q, %v), want empty", s.name, got, ok)
			}
			if got := fc.Replace("", '*', s.fn); got != "" {
				t.Fatalf("Replace(empty, %s) = %q, want empty", s.name, got)
			}
			// 全是被 skip 的字符时不能越界，也不能命中。
			if got, ok := fc.HasWord("  ...  ", s.fn); s.name != "none" && (ok || got != "") {
				t.Fatalf("HasWord(all-skip, %s) = (%q, %v), want empty", s.name, got, ok)
			}
			_ = fc.Replace("  ...  ", '*', s.fn)
			_ = fc.Find("  ...  ", s.fn)
		}
	}
	// 无词库时任意文本都应无命中且替换/查找不 panic。
	for _, text := range []string{"a", "abc", "操", "😀😀", strings.Repeat("x", 10000)} {
		if got, ok := empty.HasWord(text, nil); ok || got != "" {
			t.Fatalf("empty dict HasWord(%q) = (%q, %v)", text[:min(len(text), 10)], got, ok)
		}
		if got := empty.Replace(text, '*', skipSpacePunct); got != text {
			t.Fatalf("empty dict Replace changed content")
		}
		if got := empty.Find(text, skipSpacePunct); len(got) != 0 {
			t.Fatalf("empty dict Find = %v", got)
		}
	}
}

// 单字/短词位于文本首、中、尾及多字节字符边界都应正确命中。
func TestBoundaryDirtyWordPositions(t *testing.T) {
	c := NewFastCheck(true)
	for _, w := range []string{"操", "啦萨", "😀", "★", "bc"} {
		c.AddWord(w)
	}
	cases := []struct {
		text string
		want string
		ok   bool
	}{
		{"操", "操", true},
		{"操操", "操", true},
		{"a操", "操", true},
		{"啦操", "操", true},
		{"啦啦操", "操", true},
		{"操啦啦", "操", true},
		{"x操x", "操", true},
		{"😀", "😀", true},
		{"😀😀", "😀", true},
		{"x😀", "😀", true},
		{"★", "★", true},
		{"bc", "BC", true}, // ignoreCase 返回匹配到的规范化文本
		{"队伍", "", false},
		{"啦 啦 操", "操", true},
		{"lala", "", false},
	}
	for _, tc := range cases {
		for _, skip := range []func(rune) bool{nil, skipSpacePunct} {
			got, ok := c.HasWord(tc.text, skip)
			if ok != tc.ok || (tc.ok && got != tc.want) {
				t.Fatalf("HasWord(%q, skip=%v) = (%q, %v), want (%q, %v)", tc.text, skip != nil, got, ok, tc.want, tc.ok)
			}
			// Replace/Find 对相同文本不能 panic，且输出 rune 数量不变。
			if out := c.Replace(tc.text, '*', skip); len([]rune(out)) != len([]rune(tc.text)) {
				t.Fatalf("Replace(%q) rune len changed: %q", tc.text, out)
			}
			for _, hit := range c.Find(tc.text, skip) {
				if hit == "" {
					t.Fatalf("Find(%q) returned empty hit", tc.text)
				}
			}
		}
	}
}

// skip 函数在文本首尾/词中间/全跳过/全不跳时不得越界。
func TestBoundarySkipEdges(t *testing.T) {
	c := NewFastCheck(false)
	for _, w := range []string{"ab", "abc", "bc"} {
		c.AddWord(w)
	}
	cases := []struct {
		text string
		skip func(rune) bool
		want bool
	}{
		{"", nil, false},
		{"ab", nil, true},
		{"a", nil, false},
		{" abc ", skipSpacePunct, true},
		{"a b", skipSpacePunct, true},
		{"a.b", skipSpacePunct, true},
		{"a...b", skipSpacePunct, true},
		{"...ab...", skipSpacePunct, true},
		{"ab...", skipSpacePunct, true},
		{"...", skipSpacePunct, false},
		{"...a", skipSpacePunct, false},
		{"a...", skipSpacePunct, false},
		{"a", allSkip, false},
		{"ab", allSkip, false},
		{"ab", noSkip, true},
		{"a b", noSkip, false},
	}
	for _, tc := range cases {
		_, ok := c.HasWord(tc.text, tc.skip)
		if ok != tc.want {
			t.Fatalf("HasWord(%q) matched=%v, want %v", tc.text, ok, tc.want)
		}
		_ = c.Find(tc.text, tc.skip)
		_ = c.Replace(tc.text, '*', tc.skip)
	}
}

// 词长边界：1、MaxStrLen、超长词（含 MaxTextLen 以内）匹配/替换不越界。
func TestBoundaryWordLengths(t *testing.T) {
	c := NewFastCheck(true)
	words := []string{
		"x",
		strings.Repeat("a", MaxStrLen),
		strings.Repeat("b", MaxStrLen+1),
		strings.Repeat("c", 32),
		strings.Repeat("d", MaxTextLen),
	}
	for _, w := range words {
		if !c.AddWord(w) {
			t.Fatalf("AddWord(len=%d) returned false", len([]rune(w)))
		}
		if !c.AddWord(w) {
			// duplicate expected false; ignore
		} else {
			t.Fatalf("duplicate AddWord(len=%d) returned true", len([]rune(w)))
		}
	}
	for _, w := range words {
		for _, text := range []string{w, "z" + w, w + "z", "z" + w + "z"} {
			if got, ok := c.HasWord(text, nil); !ok || got == "" {
				t.Fatalf("HasWord(len(word)=%d, len(text)=%d) missed", len([]rune(w)), len([]rune(text)))
			}
			if got := c.Replace(text, '*', nil); got == text {
				t.Fatalf("Replace(len(word)=%d) did not change text", len([]rune(w)))
			}
		}
	}
}

// AddWord 空串/重复、AddWhitelist 空参数、零值 FastCheck 与 nil 接收者都不应 panic。
func TestBoundaryConfigMethods(t *testing.T) {
	var zero FastCheck
	if zero.AddWord("") {
		t.Fatal("empty word should be rejected")
	}
	if !zero.AddWord("abc") {
		t.Fatal("zero-value FastCheck should lazily initialize and add word")
	}
	if got, ok := zero.HasWord("xabc", nil); !ok || got != "abc" {
		t.Fatalf("zero-value HasWord = (%q, %v), want (abc, true)", got, ok)
	}
	zero.AddWhitelist()
	zero.AddWhitelist("abc")
	if got, ok := zero.HasWord("xabc", nil); ok || got != "" {
		t.Fatalf("whitelisted zero-value HasWord = (%q, %v), want empty", got, ok)
	}
	_ = zero.Find("abcdef", nil)
	_ = zero.Replace("abcdef", '*', nil)

	var nilFC *FastCheck
	if nilFC.AddWord("a") {
		t.Fatal("nil receiver AddWord should return false")
	}
	nilFC.AddWhitelist("a")
	if got := nilFC.Find("a", nil); got != nil {
		t.Fatalf("nil receiver Find = %v, want nil", got)
	}
	if got := nilFC.Replace("abc", '*', nil); got != "abc" {
		t.Fatalf("nil receiver Replace = %q, want abc", got)
	}
	if got, ok := nilFC.HasWord("abc", nil); ok || got != "" {
		t.Fatalf("nil receiver HasWord = (%q, %v), want empty", got, ok)
	}

	c := NewFastCheck(true)
	if c.AddWord("") {
		t.Fatal("empty word should be rejected")
	}
	if !c.AddWord("AbC") {
		t.Fatal("first AddWord should succeed")
	}
	if c.AddWord("abc") {
		t.Fatal("duplicate case-insensitive AddWord should return false")
	}
	c.AddWhitelist()
	c.AddWhitelist("ABC")
	if _, ok := c.HasWord("abc", nil); ok {
		t.Fatal("whitelisted word should not match")
	}
}

// Find/Replace 在重叠词、重复词、多字节替换时索引不越界。
func TestBoundaryOverlapsAndMultibyteReplace(t *testing.T) {
	c := NewFastCheck(false)
	for _, w := range []string{"a", "ab", "abc", "b", "bc", "c", "😀", "😀😀"} {
		c.AddWord(w)
	}
	for _, text := range []string{"abc", "abcabc", "😀😀😀", "a😀b😀c", "aaa", "bbbccc"} {
		found := c.Find(text, nil)
		if len(found) == 0 {
			t.Fatalf("Find(%q) unexpectedly empty", text)
		}
		replaced := c.Replace(text, '★', nil)
		if got := []rune(replaced); len(got) != len([]rune(text)) {
			t.Fatalf("Replace(%q) rune length = %d, want %d", text, len(got), len([]rune(text)))
		}
	}
}

// 随机模糊测试：任意文本/skip 下 HasWord/Find/Replace 不得 panic 或越界。
func FuzzFastCheckBoundary(f *testing.F) {
	for _, seed := range []string{"", "a", "操", "啦啦操", "a b.c", "😀★", strings.Repeat("x", MaxStrLen+2), "2 girls 1 cup"} {
		f.Add(seed, uint8(0))
	}
	f.Fuzz(func(t *testing.T, text string, skipMode uint8) {
		for _, ignoreCase := range []bool{true, false} {
			c := NewFastCheck(ignoreCase)
			for _, w := range []string{"a", "操", "ab", "abc", "啦萨", "😀", "2 girls 1 cup", strings.Repeat("x", MaxStrLen+1)} {
				c.AddWord(w)
			}
			c.AddWhitelist("abc", "😀")
			var skip func(rune) bool
			switch skipMode % 4 {
			case 1:
				skip = skipSpacePunct
			case 2:
				skip = allSkip
			case 3:
				skip = noSkip
			}
			found := c.Find(text, skip)
			for _, hit := range found {
				if hit == "" {
					t.Fatalf("Find returned empty hit for %q", text)
				}
			}
			replaced := c.Replace(text, '*', skip)
			if got, want := len([]rune(replaced)), len([]rune(text)); got != want {
				t.Fatalf("Replace(%q) rune len=%d, want %d", text, got, want)
			}
			_, _ = c.HasWord(text, skip)
			// 边界：文本长度不超过 MaxTextLen 时可安全作为词加入再查询。
			if len(text) <= MaxTextLen {
				c.AddWord(text)
				_, _ = c.HasWord(text, skip)
				_ = c.Replace(text, '*', skip)
				_ = c.Find(text, skip)
			}
		}
	})
}

// 非法 UTF-8（忽略大小写时会扩展出更多字节）与 255 rune 长词都不能 panic。
func TestBoundaryInvalidUTF8AndMaxRunes(t *testing.T) {
	c := NewFastCheck(true)
	invalid := strings.Repeat("\xff", MaxTextLen)
	if !c.AddWord(invalid) {
		t.Fatal("invalid utf8 max-length word should be accepted")
	}
	if _, ok := c.HasWord(invalid, nil); !ok {
		t.Fatal("invalid utf8 word should match itself")
	}
	if got := c.Replace(invalid, '*', nil); got == invalid {
		t.Fatal("invalid utf8 word should be replaced")
	}

	// 255 个多字节 rune（字节长度 > MaxTextLen）在按 rune 计长后也应可加入/匹配。
	cn := strings.Repeat("脏", MaxTextLen)
	c2 := NewFastCheck(false)
	if !c2.AddWord(cn) {
		t.Fatal("255-rune multibyte word should be accepted")
	}
	if hit, ok := c2.HasWord("x"+cn+"y", nil); !ok || hit != cn {
		t.Fatalf("255-rune word match = (%d runes, %v)", len([]rune(hit)), ok)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("word longer than MaxTextLen runes should panic")
		}
	}()
	c2.AddWord(strings.Repeat("脏", MaxTextLen+1))
}
