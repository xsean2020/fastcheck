package fastcheck

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	MaxStrLen  = 7
	MaxTextLen = math.MaxUint8 // 脏词长度不能超过255

	// 非根节点子节点数达到该阈值时，额外建 map 加速高频状态转移。
	hotChildThreshold = 8
	// 超过该容量的临时缓冲区不复用，避免 Pool 长期持有超大对象。
	maxPooledBufCap = 4096
)

func upperRune(r rune) rune {
	if r < utf8.RuneSelf {
		if r >= 'a' && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}
	return unicode.ToUpper(r)
}

func min(a, b int) int {
	if a > b {
		return b
	}
	return a
}

type Letter struct {
	Pos    uint8  // Position of this character in a string
	Length uint8  // Length of string starting with this character
	Max    uint16 // Maximum length of string starting with this character
	Min    uint8  // Minimum length of string starting with this character
	IsEnd  uint8  // Indicates if this is the end character
}

func (l *Letter) String() string {
	return fmt.Sprintf("%b %v %v %v", l.Pos, l.Max, l.Min, l.IsEnd)
}

func (l *Letter) IsFirst() bool {
	if l == nil {
		return false
	}
	return l.Pos&1 == 1
}

func (l *Letter) SetMin(min uint8) {
	if l.Min < min {
		return
	}
	l.Min = min
}

func (l *Letter) SetMax(max uint16) {
	if l.Max > max {
		return
	}
	l.Max = max
}

func (l *Letter) CheckPos(pos int) bool {
	if pos > MaxStrLen {
		pos = MaxStrLen
	}
	return (l.Pos & uint8(1<<pos)) > 0
}

func (l *Letter) SetPos(pos int) {
	if pos > MaxStrLen {
		pos = MaxStrLen
	}
	l.Pos |= uint8(1 << pos)
}

func (l *Letter) SetLen(len int) {
	if len -= 1; len > MaxStrLen {
		len = MaxStrLen
	}
	l.Length |= uint8(1 << len)
}

func (l *Letter) CheckLen(len int) bool {
	if len -= 1; len > MaxStrLen {
		len = MaxStrLen
	}
	return (l.Length & uint8(1<<len)) > 0
}

// acNode Aho-Corasick 自动机节点，下标全部使用 int32 降低内存占用。
// children 使用紧凑 CSR 布局：节点 i 的子节点位于 [firstChild, firstChild+childCount)，
// edgeLabels/edgeNodes 按 label 升序排列，低度数节点用二分查找；度数 >= hotChildThreshold
// 的高频节点额外通过 hot 指向 map 加速查找。
type acNode struct {
	firstChild int32
	childCount int32
	fail       int32
	dictLink   int32
	word       int32 // words 下标；非终止节点为 -1
	hot        int32 // hotChildren 下标；-1 表示无常驻 map
}

const bmpRuneLimit = 1 << 16

type FastCheck struct {
	hashSet    map[string]struct{}
	whitelist  map[string]struct{}
	ignoreCase bool

	// 以下字段由 buildLocked 在写锁下重建，查询在读锁下使用。
	words      []string
	wordLens   []int32
	nodes      []acNode
	edgeLabels []rune
	edgeNodes  []int32
	// firstBits/firstUpper 是词首首字符集合，用于扫描前快速过滤无脏词文本。
	firstBits    []uint64
	firstUpper   map[rune]struct{}
	rootChildren map[rune]int32
	hotChildren  []map[rune]int32
	built        bool
	sync.RWMutex
}

type runeBuffer struct{ data []rune }
type intBuffer struct{ data []int }

var (
	runeBufPool = sync.Pool{New: func() any { return &runeBuffer{data: make([]rune, 0, 128)} }}
	intBufPool  = sync.Pool{New: func() any { return &intBuffer{data: make([]int, 0, 128)} }}
)

func getRuneBuf(n int) *runeBuffer {
	if n > maxPooledBufCap {
		return &runeBuffer{data: make([]rune, 0, n)}
	}
	buf := runeBufPool.Get().(*runeBuffer)
	if cap(buf.data) < n {
		buf.data = make([]rune, 0, n)
	}
	buf.data = buf.data[:0]
	return buf
}

func putRuneBuf(buf *runeBuffer) {
	if buf == nil {
		return
	}
	if cap(buf.data) <= maxPooledBufCap {
		buf.data = buf.data[:0]
		runeBufPool.Put(buf)
	}
}

func getIntBuf(n int) *intBuffer {
	if n > maxPooledBufCap {
		return &intBuffer{data: make([]int, 0, n)}
	}
	buf := intBufPool.Get().(*intBuffer)
	if cap(buf.data) < n {
		buf.data = make([]int, 0, n)
	}
	buf.data = buf.data[:0]
	return buf
}

func putIntBuf(buf *intBuffer) {
	if buf == nil {
		return
	}
	if cap(buf.data) <= maxPooledBufCap {
		buf.data = buf.data[:0]
		intBufPool.Put(buf)
	}
}

func NewFastCheck(ignoreCase bool) *FastCheck {
	return &FastCheck{
		hashSet:    make(map[string]struct{}),
		ignoreCase: ignoreCase,
		whitelist:  make(map[string]struct{}),
	}
}

func (fc *FastCheck) AddWhitelist(words ...string) {
	if fc == nil {
		return
	}
	fc.Lock()
	defer fc.Unlock()
	if fc.whitelist == nil {
		fc.whitelist = make(map[string]struct{})
	}
	for _, word := range words {
		if fc.ignoreCase {
			word = strings.ToUpper(word)
		}
		if !utf8.ValidString(word) {
			word = string([]rune(word))
		}
		fc.whitelist[word] = struct{}{}
	}
}

func (fc *FastCheck) AddWord(text string) bool {
	if fc == nil || len(text) == 0 {
		return false
	}
	if fc.ignoreCase {
		text = strings.ToUpper(text)
	}
	if utf8.RuneCountInString(text) > MaxTextLen {
		panic("text too long")
	}
	// 规范化非法 UTF-8，保证 hashSet key 与 rune 序列一致。
	if !utf8.ValidString(text) {
		text = string([]rune(text))
	}

	fc.Lock()
	defer fc.Unlock()
	if fc.hashSet == nil {
		fc.hashSet = make(map[string]struct{})
	}
	if _, ok := fc.hashSet[text]; ok {
		return false
	}
	fc.hashSet[text] = struct{}{}
	fc.built = false
	return true
}

func (fc *FastCheck) inWhitelist(word string) bool {
	_, ok := fc.whitelist[word]
	return ok
}

type wordEntry struct {
	text  string
	runes []rune
}

func lessRunes(a, b []rune) bool {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func commonPrefixRunes(a, b []rune) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func childOf(nodes []acNode, edgeLabels []rune, edgeNodes []int32, node int32, r rune) int32 {
	n := &nodes[node]
	lo, hi := int(n.firstChild), int(n.firstChild+n.childCount)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		label := edgeLabels[mid]
		if label < r {
			lo = mid + 1
		} else if label > r {
			hi = mid
		} else {
			return edgeNodes[mid]
		}
	}
	return -1
}

func (fc *FastCheck) child(node int32, r rune) int32 {
	if node == 0 {
		if next, ok := fc.rootChildren[r]; ok {
			return next
		}
		return -1
	}
	n := &fc.nodes[node]
	if n.hot >= 0 {
		if next, ok := fc.hotChildren[n.hot][r]; ok {
			return next
		}
		return -1
	}
	return childOf(fc.nodes, fc.edgeLabels, fc.edgeNodes, node, r)
}

func (fc *FastCheck) isFirstRune(r rune) bool {
	if r >= 0 && r < bmpRuneLimit {
		return fc.firstBits[r>>6]&(uint64(1)<<(uint(r)&63)) != 0
	}
	if fc.firstUpper == nil {
		return false
	}
	_, ok := fc.firstUpper[r]
	return ok
}

func (fc *FastCheck) buildLocked() {
	entries := make([]wordEntry, 0, len(fc.hashSet))
	for word := range fc.hashSet {
		entries = append(entries, wordEntry{text: word, runes: []rune(word)})
	}
	sort.Slice(entries, func(i, j int) bool {
		return lessRunes(entries[i].runes, entries[j].runes)
	})

	parent := []int32{0}
	labels := []rune{0}
	nodeWords := []int32{-1}
	childCounts := []int32{0}
	path := []int32{0}
	var prev []rune
	for wi, e := range entries {
		lcp := commonPrefixRunes(prev, e.runes)
		path = path[:lcp+1]
		for k := lcp; k < len(e.runes); k++ {
			parentNode := path[k]
			id := int32(len(parent))
			parent = append(parent, parentNode)
			labels = append(labels, e.runes[k])
			nodeWords = append(nodeWords, -1)
			childCounts = append(childCounts, 0)
			childCounts[parentNode]++
			path = append(path, id)
		}
		nodeWords[path[len(e.runes)]] = int32(wi)
		prev = e.runes
	}

	nodeTotal := int32(len(parent))
	nodes := make([]acNode, nodeTotal)
	slot := make([]int32, nodeTotal)
	var edgeTotal int32
	for i := int32(0); i < nodeTotal; i++ {
		nodes[i].firstChild = edgeTotal
		nodes[i].childCount = childCounts[i]
		nodes[i].word = nodeWords[i]
		nodes[i].hot = -1
		slot[i] = edgeTotal
		edgeTotal += childCounts[i]
	}
	// 节点按排序后的词表 DFS 顺序创建，同一父节点下子节点 label 天然升序。
	edgeNodes := make([]int32, edgeTotal)
	edgeLabels := make([]rune, edgeTotal)
	for child := int32(1); child < nodeTotal; child++ {
		p := parent[child]
		idx := slot[p]
		edgeNodes[idx] = child
		edgeLabels[idx] = labels[child]
		slot[p] = idx + 1
	}

	queue := make([]int32, 0, nodeTotal)
	rootFirst, rootCount := nodes[0].firstChild, nodes[0].childCount
	for idx := rootFirst; idx < rootFirst+rootCount; idx++ {
		c := edgeNodes[idx]
		nodes[c].fail = 0
		nodes[c].dictLink = 0
		queue = append(queue, c)
	}
	for head := 0; head < len(queue); head++ {
		v := queue[head]
		first, count := nodes[v].firstChild, nodes[v].childCount
		for idx := first; idx < first+count; idx++ {
			c := edgeNodes[idx]
			r := edgeLabels[idx]
			f := nodes[v].fail
			next := int32(-1)
			for f != 0 {
				if n := childOf(nodes, edgeLabels, edgeNodes, f, r); n >= 0 {
					next = n
					break
				}
				f = nodes[f].fail
			}
			if next < 0 {
				if n := childOf(nodes, edgeLabels, edgeNodes, 0, r); n >= 0 && n != c {
					next = n
				}
			}
			if next < 0 {
				next = 0
			}
			nodes[c].fail = next
			if nodes[next].word >= 0 {
				nodes[c].dictLink = next
			} else {
				nodes[c].dictLink = nodes[next].dictLink
			}
			queue = append(queue, c)
		}
	}

	words := make([]string, len(entries))
	wordLens := make([]int32, len(entries))
	for i, e := range entries {
		words[i] = e.text
		wordLens[i] = int32(len(e.runes))
	}

	firstBits := make([]uint64, bmpRuneLimit/64)
	var firstUpper map[rune]struct{}
	rootChildren := make(map[rune]int32, rootCount)
	for idx := rootFirst; idx < rootFirst+rootCount; idx++ {
		r := edgeLabels[idx]
		rootChildren[r] = edgeNodes[idx]
		if r >= 0 && r < bmpRuneLimit {
			firstBits[r>>6] |= uint64(1) << (uint(r) & 63)
		} else {
			if firstUpper == nil {
				firstUpper = make(map[rune]struct{})
			}
			firstUpper[r] = struct{}{}
		}
	}

	// 高频节点（子节点数 >= hotChildThreshold）额外建常驻 map，减少二分查找次数。
	var hotChildren []map[rune]int32
	for i := int32(1); i < nodeTotal; i++ {
		cc := int(nodes[i].childCount)
		if cc < hotChildThreshold {
			continue
		}
		m := make(map[rune]int32, cc)
		first := nodes[i].firstChild
		end := first + nodes[i].childCount
		for idx := first; idx < end; idx++ {
			m[edgeLabels[idx]] = edgeNodes[idx]
		}
		nodes[i].hot = int32(len(hotChildren))
		hotChildren = append(hotChildren, m)
	}

	fc.words = words
	fc.wordLens = wordLens
	fc.nodes = nodes
	fc.edgeLabels = edgeLabels
	fc.edgeNodes = edgeNodes
	fc.firstBits = firstBits
	fc.firstUpper = firstUpper
	fc.rootChildren = rootChildren
	fc.hotChildren = hotChildren
	fc.built = true
}

func (fc *FastCheck) ensureBuilt() {
	for {
		fc.RLock()
		built := fc.built
		fc.RUnlock()
		if built {
			return
		}
		fc.Lock()
		if !fc.built {
			fc.buildLocked()
		}
		fc.Unlock()
	}
}

// scanRunesLocked 扫描 rune 序列（调用方持读锁且 fc.built=true）。
// origIdx 为调用方复用的缓冲区（len=0），回调中为规范化位置到 runes 下标映射。
func (fc *FastCheck) scanRunesLocked(runes []rune, skip func(rune) bool, origIdx []int, onMatch func(origIdx []int, start, end int, word int32) bool) bool {
	started := false
	normPos := -1
	var state int32
	for i, raw := range runes {
		r := raw
		if fc.ignoreCase {
			r = upperRune(r)
		}
		if !started {
			if skip != nil && skip(r) {
				continue
			}
			if !fc.isFirstRune(r) {
				continue
			}
			started = true
		} else if skip != nil && skip(r) {
			continue
		}
		normPos++
		origIdx = append(origIdx, i)

		next := int32(-1)
		for state != 0 {
			if n := fc.child(state, r); n >= 0 {
				next = n
				break
			}
			state = fc.nodes[state].fail
		}
		if next < 0 {
			if n, ok := fc.rootChildren[r]; ok {
				next = n
			} else {
				next = 0
			}
		}
		state = next
		if state == 0 {
			continue
		}
		for n := state; n != 0; n = fc.nodes[n].dictLink {
			w := fc.nodes[n].word
			if w < 0 || fc.inWhitelist(fc.words[w]) {
				continue
			}
			start := normPos - int(fc.wordLens[w]) + 1
			if start < 0 {
				continue
			}
			if onMatch(origIdx, start, normPos, w) {
				return true
			}
		}
	}
	return false
}

// scanStringLocked 直接扫描字符串，避免 []rune / ToUpper 临时分配（HasWord 路径）。
// 纯 ASCII 走字节快速路径；遇到非 ASCII 字节立即回退到 rune 扫描。
func (fc *FastCheck) scanStringLocked(str string, skip func(rune) bool, onMatch func(start, end int, word int32) bool) bool {
	started := false
	normPos := -1
	var state int32
	for i := 0; i < len(str); i++ {
		b := str[i]
		if b >= utf8.RuneSelf {
			return fc.scanUnicodeStringLocked(str, skip, onMatch)
		}
		r := rune(b)
		if fc.ignoreCase && r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		if !started {
			if skip != nil && skip(r) {
				continue
			}
			if !fc.isFirstRune(r) {
				continue
			}
			started = true
		} else if skip != nil && skip(r) {
			continue
		}
		normPos++

		next := int32(-1)
		for state != 0 {
			if n := fc.child(state, r); n >= 0 {
				next = n
				break
			}
			state = fc.nodes[state].fail
		}
		if next < 0 {
			if n, ok := fc.rootChildren[r]; ok {
				next = n
			} else {
				next = 0
			}
		}
		state = next
		if state == 0 {
			continue
		}
		for n := state; n != 0; n = fc.nodes[n].dictLink {
			w := fc.nodes[n].word
			if w < 0 || fc.inWhitelist(fc.words[w]) {
				continue
			}
			start := normPos - int(fc.wordLens[w]) + 1
			if start < 0 {
				continue
			}
			if onMatch(start, normPos, w) {
				return true
			}
		}
	}
	return false
}

// scanUnicodeStringLocked 处理包含非 ASCII 字符的字符串路径。
func (fc *FastCheck) scanUnicodeStringLocked(str string, skip func(rune) bool, onMatch func(start, end int, word int32) bool) bool {
	started := false
	normPos := -1
	var state int32
	for _, raw := range str {
		r := raw
		if fc.ignoreCase {
			r = upperRune(r)
		}
		if !started {
			if skip != nil && skip(r) {
				continue
			}
			if !fc.isFirstRune(r) {
				continue
			}
			started = true
		} else if skip != nil && skip(r) {
			continue
		}
		normPos++

		next := int32(-1)
		for state != 0 {
			if n := fc.child(state, r); n >= 0 {
				next = n
				break
			}
			state = fc.nodes[state].fail
		}
		if next < 0 {
			if n, ok := fc.rootChildren[r]; ok {
				next = n
			} else {
				next = 0
			}
		}
		state = next
		if state == 0 {
			continue
		}
		for n := state; n != 0; n = fc.nodes[n].dictLink {
			w := fc.nodes[n].word
			if w < 0 || fc.inWhitelist(fc.words[w]) {
				continue
			}
			start := normPos - int(fc.wordLens[w]) + 1
			if start < 0 {
				continue
			}
			if onMatch(start, normPos, w) {
				return true
			}
		}
	}
	return false
}

// Find all dirty words in the sentence
func (fc *FastCheck) Find(str string, skip func(rune) bool) []string {
	if fc == nil {
		return nil
	}
	origBuf := getRuneBuf(len(str))
	orig := origBuf.data
	for _, r := range str {
		orig = append(orig, r)
	}
	origBuf.data = orig
	intBufObj := getIntBuf(len(orig))
	intBuf := intBufObj.data

	type found struct {
		start  int
		length int
		text   string
	}
	var matches []found
	for {
		fc.ensureBuilt()
		fc.RLock()
		if !fc.built {
			fc.RUnlock()
			continue
		}
		fc.scanRunesLocked(orig, skip, intBuf, func(origIdx []int, start, end int, _ int32) bool {
			var b strings.Builder
			for k := start; k <= end; k++ {
				b.WriteRune(orig[origIdx[k]])
			}
			matches = append(matches, found{start: start, length: end - start + 1, text: b.String()})
			return false
		})
		fc.RUnlock()
		break
	}
	putIntBuf(intBufObj)
	putRuneBuf(origBuf)
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].start != matches[j].start {
			return matches[i].start < matches[j].start
		}
		return matches[i].length < matches[j].length
	})
	ret := make([]string, len(matches))
	for i := range matches {
		ret[i] = matches[i].text
	}
	return ret
}

// Replace the dirty words in the sentence with a specified character.
func (fc *FastCheck) Replace(str string, char rune, skip func(rune) bool) string {
	if fc == nil {
		return str
	}
	origBuf := getRuneBuf(len(str))
	orig := origBuf.data
	for _, r := range str {
		orig = append(orig, r)
	}
	origBuf.data = orig
	intBufObj := getIntBuf(len(orig))
	intBuf := intBufObj.data
	for {
		fc.ensureBuilt()
		fc.RLock()
		if !fc.built {
			fc.RUnlock()
			continue
		}
		fc.scanRunesLocked(orig, skip, intBuf, func(origIdx []int, start, end int, _ int32) bool {
			for k := start; k <= end; k++ {
				orig[origIdx[k]] = char
			}
			return false
		})
		fc.RUnlock()
		break
	}
	out := string(orig)
	putIntBuf(intBufObj)
	putRuneBuf(origBuf)
	return out
}

// Check if the sentence contains dirty words
func (fc *FastCheck) HasWord(str string, skip func(rune) bool) (string, bool) {
	if fc == nil {
		return "", false
	}
	bestStart, bestLen := -1, 0
	var bestWord int32 = -1
	for {
		fc.ensureBuilt()
		fc.RLock()
		if !fc.built {
			fc.RUnlock()
			continue
		}
		fc.scanStringLocked(str, skip, func(start, end int, word int32) bool {
			length := end - start + 1
			if bestStart < 0 || start < bestStart || (start == bestStart && length < bestLen) {
				bestStart, bestLen, bestWord = start, length, word
			}
			return false
		})
		fc.RUnlock()
		break
	}
	if bestStart < 0 || bestWord < 0 {
		return "", false
	}
	return fc.words[bestWord], true
}
