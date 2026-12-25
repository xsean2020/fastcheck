package fastcheck

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	MaxStrLen  = 7
	MaxTextLen = math.MaxUint8 // 脏词长度不能超过255
)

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

// acNode Aho-Corasick 自动机节点。
// children 使用紧凑 CSR 布局：节点 i 的子节点位于 [firstChild, firstChild+childCount)，
// edgeLabels/edgeNodes 按 label 升序排列，可通过二分查找定位。
type acNode struct {
	firstChild int
	childCount int
	fail       int
	dictLink   int
	word       int // words 下标；非终止节点为 -1
}

const bmpRuneLimit = 1 << 16

type FastCheck struct {
	hashSet    map[string]struct{}
	whitelist  map[string]struct{}
	ignoreCase bool

	// 以下字段由 buildLocked 在写锁下重建，查询在读锁下使用。
	words      []string
	wordLens   []int
	nodes      []acNode
	edgeLabels []rune
	edgeNodes  []int
	// firstBits/firstUpper 是词首首字符集合，用于扫描前快速过滤无脏词文本。
	firstBits    []uint64
	firstUpper   map[rune]struct{}
	rootChildren map[rune]int
	built        bool
	sync.RWMutex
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
		word = string([]rune(word))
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
	text = string([]rune(text))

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

func childOf(nodes []acNode, edgeLabels []rune, edgeNodes []int, node int, r rune) int {
	n := &nodes[node]
	lo, hi := n.firstChild, n.firstChild+n.childCount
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

func (fc *FastCheck) child(node int, r rune) int {
	if node == 0 {
		if next, ok := fc.rootChildren[r]; ok {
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

	parent := []int{0}
	labels := []rune{0}
	nodeWords := []int{-1}
	childCounts := []int{0}
	path := []int{0}
	var prev []rune
	for wi, e := range entries {
		lcp := commonPrefixRunes(prev, e.runes)
		path = path[:lcp+1]
		for k := lcp; k < len(e.runes); k++ {
			parentNode := path[k]
			id := len(parent)
			parent = append(parent, parentNode)
			labels = append(labels, e.runes[k])
			nodeWords = append(nodeWords, -1)
			childCounts = append(childCounts, 0)
			childCounts[parentNode]++
			path = append(path, id)
		}
		nodeWords[path[len(e.runes)]] = wi
		prev = e.runes
	}

	nodeTotal := len(parent)
	nodes := make([]acNode, nodeTotal)
	slot := make([]int, nodeTotal)
	edgeTotal := 0
	for i := 0; i < nodeTotal; i++ {
		nodes[i].firstChild = edgeTotal
		nodes[i].childCount = childCounts[i]
		nodes[i].word = nodeWords[i]
		slot[i] = edgeTotal
		edgeTotal += childCounts[i]
	}
	// 节点按排序后的词表 DFS 顺序创建，同一父节点下子节点 label 天然升序。
	edgeNodes := make([]int, edgeTotal)
	edgeLabels := make([]rune, edgeTotal)
	for child := 1; child < nodeTotal; child++ {
		p := parent[child]
		idx := slot[p]
		edgeNodes[idx] = child
		edgeLabels[idx] = labels[child]
		slot[p] = idx + 1
	}

	queue := make([]int, 0, nodeTotal)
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
			next := -1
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
	wordLens := make([]int, len(entries))
	for i, e := range entries {
		words[i] = e.text
		wordLens[i] = len(e.runes)
	}

	firstBits := make([]uint64, bmpRuneLimit/64)
	var firstUpper map[rune]struct{}
	rootChildren := make(map[rune]int, rootCount)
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

	fc.words = words
	fc.wordLens = wordLens
	fc.nodes = nodes
	fc.edgeLabels = edgeLabels
	fc.edgeNodes = edgeNodes
	fc.firstBits = firstBits
	fc.firstUpper = firstUpper
	fc.rootChildren = rootChildren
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

// scanLocked 调用方必须持有读锁且 fc.built 为 true。
// onMatch 返回 true 时提前结束扫描；参数为规范化下标到原始 rune 下标映射（needOrigIdx=false 时为 nil）、匹配起止下标及词下标。
func (fc *FastCheck) scanLocked(runes []rune, skip func(rune) bool, needOrigIdx bool, onMatch func(origIdx []int, start, end, word int) bool) bool {
	// 快速过滤：找到第一个可能作为词首的 rune 前，无需构建规范化序列。
	startPos := -1
	for i, r := range runes {
		if skip != nil && skip(r) {
			continue
		}
		if fc.isFirstRune(r) {
			startPos = i
			break
		}
	}
	if startPos < 0 {
		return false
	}

	var origIdx []int
	if needOrigIdx {
		origIdx = make([]int, 0, len(runes)-startPos)
	}
	state := 0
	normPos := -1
	for i := startPos; i < len(runes); i++ {
		r := runes[i]
		if i != startPos && skip != nil && skip(r) {
			continue
		}
		normPos++
		if needOrigIdx {
			origIdx = append(origIdx, i)
		}
		for state != 0 {
			if next := fc.child(state, r); next >= 0 {
				state = next
				break
			}
			state = fc.nodes[state].fail
		}
		if state == 0 {
			if next := fc.child(0, r); next >= 0 {
				state = next
			}
		}
		if state == 0 {
			continue
		}
		for n := state; n != 0; n = fc.nodes[n].dictLink {
			w := fc.nodes[n].word
			if w < 0 {
				continue
			}
			if fc.inWhitelist(fc.words[w]) {
				continue
			}
			start := normPos - fc.wordLens[w] + 1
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

// Find all dirty words in the sentence
func (fc *FastCheck) Find(str string, skip func(rune) bool) []string {
	if fc == nil {
		return nil
	}
	orig := []rune(str)
	var upper []rune
	if fc.ignoreCase {
		upper = []rune(strings.ToUpper(str))
	} else {
		upper = orig
	}
	if len(upper) != len(orig) {
		orig = append([]rune(nil), upper...)
	}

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
		fc.scanLocked(upper, skip, true, func(origIdx []int, start, end, _ int) bool {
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
	orig := []rune(str)
	var upper []rune
	if fc.ignoreCase {
		upper = []rune(strings.ToUpper(str))
	} else {
		upper = orig
	}
	if len(upper) != len(orig) {
		orig = append([]rune(nil), upper...)
	}
	for {
		fc.ensureBuilt()
		fc.RLock()
		if !fc.built {
			fc.RUnlock()
			continue
		}
		fc.scanLocked(upper, skip, true, func(origIdx []int, start, end, _ int) bool {
			for k := start; k <= end; k++ {
				orig[origIdx[k]] = char
			}
			return false
		})
		fc.RUnlock()
		break
	}
	return string(orig)
}

// Check if the sentence contains dirty words
func (fc *FastCheck) HasWord(str string, skip func(rune) bool) (string, bool) {
	if fc == nil {
		return "", false
	}
	if fc.ignoreCase {
		str = strings.ToUpper(str)
	}
	runes := []rune(str)

	bestStart, bestLen := -1, 0
	bestWord := ""
	for {
		fc.ensureBuilt()
		fc.RLock()
		if !fc.built {
			fc.RUnlock()
			continue
		}
		fc.scanLocked(runes, skip, false, func(_ []int, start, end, word int) bool {
			length := end - start + 1
			if bestStart < 0 || start < bestStart || (start == bestStart && length < bestLen) {
				bestStart, bestLen, bestWord = start, length, fc.words[word]
			}
			return false
		})
		fc.RUnlock()
		break
	}
	if bestStart < 0 {
		return "", false
	}
	return bestWord, true
}
