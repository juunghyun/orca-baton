package fold

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// bili kernel/src/config.ts 의 기본값과 같다.
const (
	keepRecentMsgs   = 3     // preserveRecentMessages
	keepRecentTokens = 5000  // preserveRecentTokens
	minRangeChars    = 5000  // compress.minCompressRange (글자 수, 한 호출의 구간 합계)
	minSummaryChars  = 50    // compress.minSummaryLength
	maxSummaryChars  = 20000 // compress.maxSummaryLength
)

const summaryHeader = "[Compressed conversation section"

// conv 는 번호를 붙인 요청 대화를 세션 상태와 겹쳐 본 것. 위치는 클라이언트가 보낸 원본 대화의 인덱스다.
type conv struct {
	msgs   []*msg
	st     *state
	pos    map[int]int    // 메시지 번호 → 위치
	usePos map[string]int // tool_use id → 그 호출이 있는 위치
	resPos map[string]int // tool_use id → 그 결과가 있는 위치
	cover  []*blockRec    // 위치별: 이 메시지를 덮는 켜진 블록
	prot   []bool         // 위치별: 보호 구역
}

func newConv(msgs []*msg, st *state) *conv {
	c := &conv{msgs: msgs, st: st, pos: map[int]int{}, usePos: map[string]int{}, resPos: map[string]int{}}
	for i, m := range msgs {
		if m.ref > 0 {
			c.pos[m.ref] = i
		}
		for _, id := range m.uses {
			c.usePos[id] = i
		}
		for _, id := range m.results {
			c.resPos[id] = i
		}
	}
	c.refresh()
	return c
}

// refresh 는 블록이 덮는 자리와 보호 구역을 다시 구한다(블록을 켜거나 끈 뒤에 부른다).
func (c *conv) refresh() {
	c.cover = make([]*blockRec, len(c.msgs))
	for _, b := range c.st.Blocks {
		i, j, ok := c.span(b)
		if !b.Active || !ok || c.afterSystem(i) || slices.ContainsFunc(c.cover[i:j+1], func(x *blockRec) bool { return x != nil }) {
			continue
		}
		for p := i; p <= j; p++ {
			c.cover[p] = b
		}
	}
	c.prot = c.protected()
}

// span 은 블록이 이 대화에서 차지하는 자리. 첫 번호와 끝 번호가 블록 길이만큼 떨어져 있어야 맞는 것으로 본다.
// 맞지 않으면(같은 세션의 다른 대화, 클라이언트가 스스로 압축한 대화) 그 블록은 적용하지 않는다.
func (c *conv) span(b *blockRec) (i, j int, ok bool) {
	if len(b.Members) == 0 {
		return 0, 0, false
	}
	i, ok1 := c.pos[b.Members[0]]
	j, ok2 := c.pos[b.Members[len(b.Members)-1]]
	return i, j, ok1 && ok2 && j-i == len(b.Members)-1
}

// afterSystem: 대화 중간의 system 메시지는 바로 뒤가 assistant 여야 한다(API 400). 그 자리에서 접기를 시작하면 요약(user)이 뒤에 온다.
func (c *conv) afterSystem(i int) bool { return i > 0 && c.msgs[i-1].role == "system" }

func (c *conv) folded() bool {
	return slices.ContainsFunc(c.cover, func(b *blockRec) bool { return b != nil })
}

// protected 는 접으면 안 되는 자리. bili recommend.ts 의 세 규칙(최근 N개, 최근 N토큰, 마지막 사용자 메시지)에
// 첫 사용자 메시지와 모르는 역할을 더했다. 블록에 덮인 메시지는 보이지 않으므로 최근 구역을 셀 때 건너뛴다.
func (c *conv) protected() []bool {
	p := make([]bool, len(c.msgs))
	first, lastAsk, lastPure := -1, -1, -1
	for i, m := range c.msgs {
		if (m.role != "user" && m.role != "assistant") || m.opaque || m.ref == 0 {
			p[i] = true
		}
		if m.role == "user" {
			if first < 0 {
				first = i
			}
			if m.asks {
				lastAsk = i
			}
			if m.pureAsk {
				lastPure = i
			}
		}
	}
	for _, i := range []int{first, lastAsk, lastPure} {
		if i >= 0 {
			p[i] = true
		}
	}
	n, tok := 0, 0
	for i := len(c.msgs) - 1; i >= 0 && (n < keepRecentMsgs || tok < keepRecentTokens); i-- {
		if c.cover[i] == nil {
			p[i] = true
			n++
			tok += c.msgs[i].tokens
		}
	}
	// 보호된 메시지의 도구 호출·결과 짝도 같이 보호한다(짝의 한쪽만 접히지 않게).
	for changed := true; changed; {
		changed = false
		for i, m := range c.msgs {
			if !p[i] {
				continue
			}
			for _, id := range m.uses {
				if j, ok := c.resPos[id]; ok && !p[j] {
					p[j], changed = true, true
				}
			}
			for _, id := range m.results {
				if j, ok := c.usePos[id]; ok && !p[j] {
					p[j], changed = true, true
				}
			}
		}
	}
	return p
}

// view 는 상류로 보낼 메시지들: 블록이 덮은 구간은 요약 한 장, 나머지는 번호표를 단 원문.
// 요약은 접힌 구간의 첫 자리에 놓인다. 첫 사용자 메시지와 최신 질문은 접히지 않으므로 요약은 늘 그 사이에 있다.
func (c *conv) view() []json.RawMessage {
	out := make([]json.RawMessage, 0, len(c.msgs))
	for i, m := range c.msgs {
		if b := c.cover[i]; b != nil {
			if i == 0 || c.cover[i-1] != b {
				out = append(out, b.message())
			}
			continue
		}
		out = append(out, m.tagged())
	}
	return out
}

func (b *blockRec) label() string {
	return refName(b.Members[0]) + "–" + refName(b.Members[len(b.Members)-1])
}

func (b *blockRec) text() string {
	head := summaryHeader + " " + b.ID + ": " + b.label() + "]"
	if b.Topic != "" {
		head += " — " + b.Topic
	}
	return head + "\n" + b.Summary
}

// message 는 요약을 user 메시지로 만든 것. 블록 ID 와 구간을 머리에 적어 모델이 decompress 에 넘길 값을 늘 볼 수 있게 한다.
func (b *blockRec) message() json.RawMessage {
	return json.RawMessage(`{"role":"user","content":[` + string(textBlock(b.text())) + `]}`)
}

type foldEntry struct {
	lo, hi         int
	topic, summary string
}

// 'm00150–m00220 topic' 머리줄. 구분자는 bili parse-compress-input.ts 가 받는 것들.
var entryRE = regexp.MustCompile(`(?i)^\s*m(\d{1,7})\s*(?:to\b|[-–—…~−－]|\.{2,3})\s*m(\d{1,7})\b(.*)$`)
var singleRE = regexp.MustCompile(`(?i)^\s*m(\d{1,7})\b(.*)$`)

// parseCompress 는 content 문자열을 구간별 요약으로 나눈다: 머리줄 다음 줄부터 다음 머리줄 전까지가 요약이다.
func parseCompress(content string) ([]foldEntry, error) {
	if !strings.Contains(content, "\n") && strings.Contains(content, `\n`) {
		content = strings.ReplaceAll(content, `\n`, "\n") // 줄바꿈을 한 번 더 이스케이프해 보낸 경우
	}
	var out []foldEntry
	var body []string
	flush := func() {
		if len(out) > 0 {
			e := &out[len(out)-1]
			e.summary = strings.TrimSpace(strings.Join(body, "\n"))
			if e.topic == "" {
				e.topic = firstLine(e.summary)
			}
		}
		body = nil
	}
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		m := entryRE.FindStringSubmatch(line)
		rest := ""
		if m != nil {
			rest = m[3]
		} else if s := singleRE.FindStringSubmatch(line); s != nil && len(out) == 0 {
			m, rest = []string{"", s[1], s[1]}, s[2] // 첫 줄에 번호가 하나뿐이면 그 메시지 하나
		}
		lo, hi := 0, 0
		if m != nil {
			lo, _ = strconv.Atoi(m[1])
			hi, _ = strconv.Atoi(m[2])
			if lo > hi {
				lo, hi = hi, lo
			}
			// 앞에 나온 구간과 겹치는 번호로 시작하는 줄은 머리줄이 아니다: 요약이 자기 구간의 번호를 인용한 것이다
			// (한 호출의 구간은 서로 겹칠 수 없다). 머리줄로 보면 요약이 그 줄에서 잘린다.
			if slices.ContainsFunc(out, func(e foldEntry) bool { return lo <= e.hi && hi >= e.lo }) {
				m = nil
			}
		}
		if m == nil {
			if len(out) == 0 {
				return nil, fmt.Errorf("content must start with a header line 'mNNNNN–mNNNNN optional topic', got %q", cut(line, 60))
			}
			body = append(body, line)
			continue
		}
		flush()
		out = append(out, foldEntry{lo: lo, hi: hi, topic: cut(strings.Trim(rest, " \t:—–-"), 80)})
	}
	flush()
	if len(out) == 0 {
		return nil, fmt.Errorf("content is empty")
	}
	return out, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimLeft(s, "# \t\n-*"), "\n")
	return cut(strings.TrimSpace(line), 60)
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// resolve 는 번호 구간을 대화의 위치 구간으로 옮긴다. 이 대화에 없는 번호는 구간 안쪽으로 가장 가까운 메시지로 본다:
// assistant 메시지에는 번호표가 없어 모델이 앞뒤 번호로 짐작해 쓸 수 있다.
func (c *conv) resolve(lo, hi int) (i, j int, ok bool) {
	i, j = -1, -1
	for p, m := range c.msgs {
		if m.ref >= lo && m.ref <= hi && m.ref > 0 {
			if i < 0 {
				i = p
			}
			j = p
		}
	}
	return i, j, i >= 0
}

// widen 은 도구 호출과 결과가 갈라지지 않고, 걸친 블록이 통째로 들어올 때까지 구간을 넓힌다(bili tool-pairs.ts).
func (c *conv) widen(i, j int) (int, int) {
	for changed := true; changed; {
		changed = false
		for p := i; p <= j; p++ {
			lo, hi := p, p
			if b := c.cover[p]; b != nil {
				lo, hi, _ = c.span(b)
			}
			for _, id := range c.msgs[p].uses {
				if r, ok := c.resPos[id]; ok {
					hi = max(hi, r)
				}
			}
			for _, id := range c.msgs[p].results {
				if u, ok := c.usePos[id]; ok {
					lo = min(lo, u)
				}
			}
			if lo < i || hi > j {
				i, j, changed = min(i, lo), max(j, hi), true
			}
		}
	}
	return i, j
}

// carve 는 보호 구역을 구간에서 뺀다: 머리의 보호 메시지는 건너뛰고, 그 뒤 첫 보호 메시지에서 자른다
// (bili unit-projection.ts: 보호된 질문의 답이 요약 위로 올라가지 않게). 그다음 짝이 갈라지지 않을 때까지 좁힌다.
func (c *conv) carve(i, j int) (int, int, int) {
	excluded := 0
	for i <= j && c.prot[i] {
		i++
		excluded++
	}
	for i <= j && c.afterSystem(i) {
		i++ // 짝이 갈라지면 아래 고리가 더 좁힌다
	}
	for p := i; p <= j; p++ {
		if c.prot[p] {
			for q := p; q <= j; q++ {
				if c.prot[q] {
					excluded++
				}
			}
			j = p - 1
			break
		}
	}
	for changed := true; changed && i <= j; {
		changed = false
		for p := i; p <= j && !changed; p++ {
			for _, id := range c.msgs[p].uses {
				if r, ok := c.resPos[id]; ok && r > j {
					j, changed = p-1, true
				}
			}
			for _, id := range c.msgs[p].results {
				if u, ok := c.usePos[id]; ok && u < i {
					i, changed = p+1, true
				}
			}
		}
	}
	return i, j, excluded
}

// compress 는 compress 호출 하나를 실행한다. 검증에 걸리면 아무것도 접지 않는다(한 호출은 전부 아니면 전무).
// 줄지 않는 구간만은 그 구간 하나를 건너뛴다: 보호 메시지에서 잘려 작아진 조각이 호출 전체를 버리게 하지 않는다.
// 접었으면 상태가 바뀌어 있고, originals(블록 ID → 접힌 메시지 원문 배열)를 호출한 쪽이 저장해야 한다.
func (c *conv) compress(content string, now time.Time) (result string, originals map[string]json.RawMessage) {
	fail := func(format string, args ...any) (string, map[string]json.RawMessage) {
		return "[Compression FAILED: " + fmt.Sprintf(format, args...) + " Nothing was folded.]", nil
	}
	entries, err := parseCompress(content)
	if err != nil {
		return fail("%v. compress takes ONE 'content' string: each block starts with its header line 'mNNNNN–mNNNNN optional topic' followed by that block's summary.", err)
	}
	for _, e := range entries {
		n, label := len([]rune(e.summary)), refName(e.lo)+"–"+refName(e.hi)
		switch {
		case n < minSummaryChars:
			return fail("summary for %s is too short (%d chars, min %d). The summary must capture the range's key information.", label, n, minSummaryChars)
		case n > maxSummaryChars:
			return fail("summary for %s is too long (%d chars, max %d). Strip noise — keep critical paths, decisions, errors and code references.", label, n, maxSummaryChars)
		}
	}

	type pending struct {
		b        *blockRec
		i, j     int
		consumed []*blockRec
	}
	var plan []pending
	var notes []string
	taken := make([]bool, len(c.msgs))
	chars, saved, nextBlock := 0, 0, c.st.NextBlock
	for _, e := range entries {
		label := refName(e.lo) + "–" + refName(e.hi)
		i, j, ok := c.resolve(e.lo, e.hi)
		if !ok {
			return fail("%s matches no message of this conversation. Use the mNNNNN numbers shown in <fold-ref> tags.", label)
		}
		i, j = c.widen(i, j)
		if slices.Contains(taken[i:j+1], true) {
			notes = append(notes, "Skipped "+label+" — it overlaps an earlier range in this call. Keep ranges disjoint.")
			continue
		}
		wj := j
		i, j, excluded := c.carve(i, j)
		if i > j {
			notes = append(notes, "Range "+label+" folded nothing — it lies inside the protected zone (first user message, latest user question, the most recent messages), which always stays visible. Do not resend it; target older ranges.")
			continue
		}
		got := refName(c.msgs[i].ref) + "–" + refName(c.msgs[j].ref)
		if excluded > 0 {
			note := fmt.Sprintf("Excluded %d protected message(s) from %s — they stay visible; do not target them in another compress call.", excluded, label)
			// 구간이 보호 메시지에서 끊겼으면 어디서 끊겼고 무엇이 남았는지 적는다: 대화 중간의 system 알림에는 번호표가 없어
			// 모델은 자기 구간이 왜 줄었는지 알 수 없고, 모르면 같은 구간을 다시 보낸다.
			if k := slices.Index(c.prot[j+1:wj+1], true); k >= 0 {
				cut, kind := j+1+k, "message"
				if c.msgs[cut].role == "system" {
					kind = "system notice"
				}
				note += fmt.Sprintf(" The range was cut at protected %s %s: it now covers only %s", kind, refName(c.msgs[cut].ref), got)
				if cut < wj {
					note += fmt.Sprintf(", and %s–%s after it stays unfolded — send that part as its own range to fold it", refName(c.msgs[cut+1].ref), refName(c.msgs[wj].ref))
				}
				note += "."
			}
			notes = append(notes, note)
		}
		b := &blockRec{ID: "b" + strconv.Itoa(nextBlock), Topic: e.topic, Summary: e.summary, Created: now.UTC().Format(time.RFC3339), Active: true}
		p, size := pending{b: b, i: i, j: j}, 0
		for q := i; q <= j; q++ {
			b.Members = append(b.Members, c.msgs[q].ref)
			if old := c.cover[q]; old == nil {
				b.Tokens += c.msgs[q].tokens
				size += c.msgs[q].chars
			} else if !slices.Contains(p.consumed, old) {
				// 안에 든 예전 블록은 새 블록이 삼킨다. 크기는 그 요약이 지금 차지하는 만큼만 센다.
				p.consumed = append(p.consumed, old)
				b.Tokens += estTokens(old.text())
				size += len([]rune(old.Summary))
			}
		}
		after := estTokens(b.text())
		if after >= b.Tokens {
			if got != label {
				got += " (requested as " + label + ")"
			}
			notes = append(notes, fmt.Sprintf("Skipped %s — no net shrink: its summary (~%d tokens) is not smaller than the ~%d tokens it would replace. Do not resend it; it can be folded later only as part of a larger range.", got, after, b.Tokens))
			continue
		}
		// 접기로 한 구간만 자리와 블록 번호를 차지한다.
		for q := i; q <= j; q++ {
			taken[q] = true
		}
		nextBlock++
		chars += size
		saved += b.Tokens - after
		plan = append(plan, p)
	}
	if len(plan) == 0 {
		return "[Compression no-op: nothing was folded and nothing failed.]\n" + strings.Join(notes, "\n") + "\nContinue your current task.", nil
	}
	if chars < minRangeChars {
		// 잘린 구간이 이 한도에 걸렸을 수 있다: 왜 작아졌는지(notes)를 같이 돌려준다.
		res, _ := fail("total compressible content too small (%d chars across %d range(s), min %d). Combine more messages into your range(s).", chars, len(plan), minRangeChars)
		return strings.Join(append([]string{res}, notes...), "\n"), nil
	}

	originals = map[string]json.RawMessage{}
	var labels, lines []string
	for _, p := range plan {
		raws := make([]json.RawMessage, 0, p.j-p.i+1)
		for q := p.i; q <= p.j; q++ {
			raws = append(raws, c.msgs[q].raw)
		}
		originals[p.b.ID] = joinArr(raws)
		for _, old := range p.consumed {
			old.Active = false
		}
		c.st.Blocks = append(c.st.Blocks, p.b)
		labels = append(labels, p.b.label())
		lines = append(lines, fmt.Sprintf(" · %s %s (%d msgs) %q", p.b.ID, p.b.label(), len(p.b.Members), p.b.Topic))
	}
	c.st.NextBlock = nextBlock
	c.refresh()
	result = fmt.Sprintf("[Compressed %s → %d block(s), ~%s tokens saved.]\n%s", strings.Join(labels, ", "), len(plan), formatK(saved), strings.Join(lines, "\n"))
	if len(notes) > 0 {
		result += "\n" + strings.Join(notes, "\n")
	}
	return result + "\nThe originals are kept. To read a block's original messages, call decompress with its blockId.", originals
}

// unfold 는 접힌 구간이 없는 것처럼 본다(관찰 모드: 받은 대화를 그대로 보낸다).
func (c *conv) unfold() {
	c.cover = make([]*blockRec, len(c.msgs))
	c.prot = c.protected()
}

// inlineMax: 이보다 긴 원문은 도구 결과에 싣지 않고 파일 위치만 알려준다(bili src/decompress-shared.ts 의 10000).
const inlineMax = 10000

// decompress 는 블록의 원문을 돌려준다. 기본은 읽기만 한다(bili 의 decompress): load 로 보관본을 읽어 save 로
// 글 파일을 남기고, 짧으면 결과에도 싣는다. 블록은 접힌 채라 캐시 접두사가 바뀌지 않는다.
// restore 면 블록을 끈다: 클라이언트가 계속 보내 온 원문이 다음 요청부터 제자리에 다시 보인다.
func (c *conv) decompress(blockID string, restore bool, load func(id string) (json.RawMessage, error), save func(id, text string) string) (result string, changed bool) {
	id := strings.ToLower(strings.TrimSpace(blockID))
	if _, err := strconv.Atoi(id); err == nil {
		id = "b" + id
	}
	var b *blockRec
	var active []string
	for _, x := range c.st.Blocks {
		if x.ID == id {
			b = x
		}
		if x.Active {
			active = append(active, x.ID)
		}
	}
	if b == nil {
		return fmt.Sprintf("[decompress FAILED: block %q not found. Active blocks: %s]", cut(blockID, 20), strings.Join(active, ", ")), false
	}
	i, _, here := c.span(b)
	var by *blockRec // 이 블록의 자리를 지금 덮고 있는 블록
	if here {
		by = c.cover[i]
	}
	if here && !b.Active && by == nil {
		return fmt.Sprintf("[Block %s is already restored — %s are visible in the conversation.]", b.ID, b.label()), false
	}
	if restore {
		switch {
		case !here:
			return fmt.Sprintf("[decompress FAILED: block %s belongs to another conversation of this session, so its messages cannot be put back here. Call decompress without restore to read them.]", b.ID), false
		case !b.Active:
			// 더 큰 블록에 삼켜진 블록: 원문은 그 블록 아래 접혀 있다
			return fmt.Sprintf("[Block %s was merged into block %s (%s), which is still folded. To bring those messages back, call decompress %s with restore: true.]",
				b.ID, by.ID, by.label(), by.ID), false
		}
		b.Active = false
		c.refresh()
		return fmt.Sprintf("[Block %s restored: %s (%d messages, ~%s tokens) are back in the conversation in their original place.]\nWhen you are done with them, fold the range again with compress.",
			b.ID, b.label(), len(b.Members), formatK(b.Tokens)), true
	}
	raw, err := load(b.ID)
	var items []json.RawMessage
	if err != nil || json.Unmarshal(raw, &items) != nil {
		return fmt.Sprintf("[Block %s: the original messages are not available. Stored summary follows.]\n%s", b.ID, b.Summary), false
	}
	var out strings.Builder
	for k, it := range items {
		out.WriteString("── ")
		if k < len(b.Members) {
			out.WriteString(refName(b.Members[k]) + " ")
		}
		out.WriteString(renderText(it))
	}
	text := out.String()
	// 크기는 돌려주는 글로 잰다: 다른 블록을 삼킨 블록의 Tokens 는 삼킨 요약의 크기라 원문보다 작다.
	head := fmt.Sprintf("[Block %s content — %d message(s), ~%s tokens", b.ID, len(items), formatK(estTokens(text)))
	path := save(b.ID, text)
	if path != "" {
		head += ", saved to " + path
	}
	const stays = "The block stays folded. Call decompress with restore: true only if you need the whole range back in the conversation."
	switch n := len([]rune(text)); {
	case n <= inlineMax:
		return head + "]\n" + text + "\n" + stays, false
	case path != "":
		return fmt.Sprintf("%s]\nToo large to return here (%d chars). Read or search that file with your own file tools: every message starts with a '── mNNNNN [role]' line. %s", head, n, stays), false
	}
	return head + ", truncated]\n" + cut(text, 40000) + "\n" + stays, false
}

// renderText 는 메시지 하나를 읽을 수 있는 글로 푼다(보관본을 도구 결과로 돌려줄 때만 쓴다).
func renderText(raw json.RawMessage) string {
	var m struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	var out strings.Builder
	out.WriteString("[" + m.Role + "]\n")
	blocks, _ := m.Content.([]any)
	if s, ok := m.Content.(string); ok {
		blocks = []any{map[string]any{"type": "text", "text": s}}
	}
	for _, b := range blocks {
		bm, _ := b.(map[string]any)
		switch bm["type"] {
		case "text":
			out.WriteString(str(bm["text"]) + "\n")
		case "tool_use":
			in, _ := json.Marshal(bm["input"])
			out.WriteString("tool_use " + str(bm["name"]) + ": " + string(in) + "\n")
		case "tool_result":
			if s, ok := bm["content"].(string); ok {
				out.WriteString("tool_result: " + s + "\n")
			}
			parts, _ := bm["content"].([]any)
			for _, p := range parts {
				pm, _ := p.(map[string]any)
				out.WriteString("tool_result: " + str(pm["text"]) + "\n")
			}
		}
	}
	return out.String()
}
