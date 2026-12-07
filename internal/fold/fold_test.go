package fold

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func userText(s string) string { return `{"role":"user","content":` + string(quote(s)) + `}` }
func asstText(s string) string {
	return `{"role":"assistant","content":[{"type":"text","text":` + string(quote(s)) + `}]}`
}

// asstUse 는 thinking 뒤에 도구를 부르는 assistant 메시지. thinking 원문에 일부러 이상한 공백을 넣었다.
func asstUse(id string) string {
	return `{"role":"assistant","content":[{"type":"thinking","thinking":"plan  ` + id + `", "signature":"sig-` + id + `"},{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"ls"}}]}`
}
func toolRes(id string, size int) string {
	return `{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + strings.Repeat("x", size) + `"}]}`
}

// story 는 13개짜리 대화. 끝의 세 개(m00011–m00013)가 최근 구역이고 m00001 이 첫 질문이다.
//
//	1 user  task one          6 asst  found it          11 user  third question
//	2 asst  use t1            7 user  second question   12 asst  use t4
//	3 user  result t1         8 asst  use t3            13 user  result t4 (크다: 최근 5,000 토큰을 혼자 채운다)
//	4 asst  use t2            9 user  result t3
//	5 user  result t2        10 asst  answer two
func story() []string {
	return []string{
		userText("task one"), asstUse("t1"), toolRes("t1", 3000), asstUse("t2"), toolRes("t2", 3000), asstText("found it"),
		userText("second question"), asstUse("t3"), toolRes("t3", 6000), asstText("answer two"),
		userText("third question"), asstUse("t4"), toolRes("t4", 24000),
	}
}

func newTestConv(t *testing.T, st *state, msgs []string) *conv {
	t.Helper()
	ms, err := parseMessages(json.RawMessage("[" + strings.Join(msgs, ",") + "]"))
	if err != nil {
		t.Fatal(err)
	}
	st.number(ms, true)
	return newConv(ms, st)
}

func freshState(t *testing.T) *state {
	t.Helper()
	st, err := loadState(filepath.Join(t.TempDir(), "none.json"))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

var labelRE = regexp.MustCompile(`m\d{5}</fold-ref>|section b\d+: m\d{5}–m\d{5}|"id":"t\d"|"text":"[a-z ]+"`)

// shape 는 view 를 한 줄로 줄인다: user 는 번호, 요약은 "b1: m…–m…", assistant 는 tool id 나 글.
func shape(view []json.RawMessage) string {
	var out []string
	for _, m := range view {
		l := labelRE.FindAllString(string(m), -1)
		s := l[len(l)-1]
		if strings.HasPrefix(string(m), `{"role":"user","content":[{"type":"text","text":"[Compressed`) {
			s = l[0]
		}
		s = strings.NewReplacer("</fold-ref>", "", "section ", "", `"id":"`, "", `"text":"`, "", `"`, "").Replace(s)
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

const okSummary = "Explored the repo: ran ls twice, found the config under internal/fold; nothing failed."

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func TestCompressFoldsARangeIntoOneSummary(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	if got := shape(c.view()); got != "m00001 t1 m00003 t2 m00005 found it m00007 t3 m00009 answer two m00011 t4 m00013" {
		t.Fatalf("unfolded view: %s", got)
	}

	// m00003 은 t1 의 결과라 호출(m00002)까지 넓어진다. m00006 까지가 한 블록.
	res, orig := c.compress("m00003–m00006 exploring\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00006 → 1 block(s), ~") || len(orig) != 1 {
		t.Fatalf("result: %s", res)
	}
	view := c.view()
	if got := shape(view); got != "m00001 b1: m00002–m00006 m00007 t3 m00009 answer two m00011 t4 m00013" {
		t.Fatalf("folded view: %s", got)
	}
	want := `{"role":"user","content":[{"type":"text","text":"[Compressed conversation section b1: m00002–m00006] — exploring\n` + okSummary + `"}]}`
	if string(view[1]) != want {
		t.Fatalf("summary message\n got %s\nwant %s", view[1], want)
	}
	// 원본은 클라이언트가 보낸 바이트 그대로 보관된다. 접히지 않은 assistant 메시지도 바이트 그대로.
	if string(orig["b1"]) != "["+strings.Join(story()[1:6], ",")+"]" || string(view[3]) != asstUse("t3") {
		t.Fatalf("originals / untouched assistant bytes changed")
	}
	if b := st.Blocks[0]; !slices.Equal(b.Members, []int{2, 3, 4, 5, 6}) || !b.Active || b.Created != "2026-01-02T03:04:05Z" || b.Tokens < 1500 {
		t.Fatalf("block: %+v", b)
	}

	// 같은 상태와 같은 대화는 언제나 같은 바이트(캐시 접두사).
	again := newTestConv(t, st, story())
	if !slices.EqualFunc(again.view(), view, func(a, b json.RawMessage) bool { return string(a) == string(b) }) {
		t.Fatal("view must be deterministic")
	}

	// 더 큰 구간이 예전 블록을 삼킨다. 보호된 첫 질문(m00001)은 빠지고, 최신 질문(m00011)에서 잘린다.
	res, orig = c.compress("m00001-m00013 everything so far\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00010 → 1 block(s)") || !strings.Contains(res, "Excluded 4 protected message(s)") {
		t.Fatalf("result: %s", res)
	}
	if got := shape(c.view()); got != "m00001 b2: m00002–m00010 m00011 t4 m00013" {
		t.Fatalf("after consuming b1: %s", got)
	}
	if st.Blocks[0].Active || !st.Blocks[1].Active || st.NextBlock != 3 || !strings.HasPrefix(string(orig["b2"]), "["+story()[1]+",") {
		t.Fatalf("b1 must be consumed by b2: %+v %+v", st.Blocks[0], st.Blocks[1])
	}

	// decompress 는 읽기만 한다: 블록은 접힌 채고, 원문은 번호 머리줄을 단 글 파일로 남는다.
	// 10,000자를 넘는 원문은 결과에 싣지 않고 파일 위치만 알려준다.
	var file string
	load := func(id string) (json.RawMessage, error) { return orig[id], nil }
	save := func(id, text string) string { file = text; return "/state/" + id + ".txt" }
	res, changed := c.decompress("b2", false, load, save)
	if changed || shape(c.view()) != "m00001 b2: m00002–m00010 m00011 t4 m00013" || !st.Blocks[1].Active {
		t.Fatalf("reading must leave the block folded: %s", shape(c.view()))
	}
	if !strings.HasPrefix(res, "[Block b2 content — 9 message(s), ~3.1K tokens, saved to /state/b2.txt]\nToo large to return here (") ||
		strings.Contains(res, "tool_result") || !strings.Contains(res, "restore: true") {
		t.Fatalf("read of a large block: %.300s", res)
	}
	if !strings.HasPrefix(file, "── m00002 [assistant]\ntool_use Bash: {\"command\":\"ls\"}\n── m00003 [user]\ntool_result: xxx") ||
		!strings.HasSuffix(file, "── m00010 [assistant]\nanswer two\n") {
		t.Fatalf("saved text: %.200s … %s", file, file[max(0, len(file)-80):])
	}
	// 삼켜진 블록도 자기 원문은 읽을 수 있다(짧으면 결과에 싣는다). 파일을 못 남겨도 글은 돌려준다.
	_, small := newTestConv(t, freshState(t), story()).compress("m00002–m00006 exploring\n"+okSummary, now)
	res, _ = c.decompress("b1", false, func(id string) (json.RawMessage, error) { return small[id], nil }, func(string, string) string { return "" })
	if !strings.HasPrefix(res, "[Block b1 content — 5 message(s), ~1.6K tokens]\n── m00002 [assistant]\n") || !strings.HasSuffix(res, "\nThe block stays folded. Call decompress with restore: true only if you need the whole range back in the conversation.") {
		t.Fatalf("read of a small block: %.200s", res)
	}

	// restore: 삼켜진 블록을 펴 달라고 하면, 그 자리를 지금 덮고 있는 블록을 알려준다(보인다고 답하면 안 된다).
	if res, changed := c.decompress("b1", true, nil, nil); changed || !strings.Contains(res, "decompress b2 with restore: true") || strings.Contains(res, "visible") {
		t.Fatalf("restore of a consumed block: %s", res)
	}
	// restore 는 블록을 끈다: 원문이 제자리에 돌아온다. 삼켜진 b1 은 꺼진 채다.
	res, changed = c.decompress(" B2 ", true, nil, nil)
	if !changed || !strings.HasPrefix(res, "[Block b2 restored: m00002–m00010 (9 messages") {
		t.Fatalf("restore: %s", res)
	}
	if got := shape(c.view()); got != "m00001 t1 m00003 t2 m00005 found it m00007 t3 m00009 answer two m00011 t4 m00013" {
		t.Fatalf("restored view: %s", got)
	}
	for _, restore := range []bool{true, false} {
		if res, changed := c.decompress("b2", restore, nil, nil); changed || !strings.Contains(res, "already restored") {
			t.Fatalf("decompress of a restored block: %s", res)
		}
	}
	if res, changed := c.decompress("b9", false, nil, nil); changed || !strings.HasPrefix(res, "[decompress FAILED: block \"b9\" not found") {
		t.Fatalf("unknown block: %s", res)
	}
}

func TestCompressRefusals(t *testing.T) {
	cases := []struct{ name, content, want string }{
		{"no header", okSummary, "[Compression FAILED: content must start with a header line"},
		{"short summary", "m00002–m00006 x\ntoo short", "[Compression FAILED: summary for m00002–m00006 is too short (9 chars, min 50)"},
		{"long summary", "m00002–m00006 x\n" + strings.Repeat("y", 20001), "is too long (20001 chars, max 20000)"},
		{"unknown numbers", "m00050–m00060 x\n" + okSummary, "[Compression FAILED: m00050–m00060 matches no message"},
		// 줄지 않는 구간은 실패가 아니라 건너뜀이다.
		{"too small", "m00006–m00007 x\n" + okSummary, "[Compression no-op: nothing was folded and nothing failed.]\nSkipped m00006–m00007 — no net shrink: its summary (~"},
		{"under 5000 chars", "m00002–m00003 x\n" + okSummary, "total compressible content too small (3"},
		{"protected only", "m00011–m00013 x\n" + okSummary, "[Compression no-op: nothing was folded and nothing failed.]\nRange m00011–m00013 folded nothing"},
		{"first question only", "m00001 x\n" + okSummary, "[Compression no-op"},
		// 한 구간이라도 걸리면 전부 접지 않는다.
		{"batch is atomic", "m00002–m00006 a\n" + okSummary + "\nm00008–m00009 b\nshort", "summary for m00008–m00009 is too short"},
	}
	for _, tc := range cases {
		st := freshState(t)
		c := newTestConv(t, st, story())
		res, orig := c.compress(tc.content, now)
		if !strings.Contains(res, tc.want) || orig != nil || len(st.Blocks) != 0 || c.folded() {
			t.Errorf("%s:\n got %s\nwant …%s…  (blocks=%d)", tc.name, res, tc.want, len(st.Blocks))
		}
	}
}

// 줄지 않는 구간은 그 구간만 건너뛴다: 같은 호출의 다른 구간은 접히고, 건너뛴 구간은 블록 번호를 쓰지 않는다.
func TestCompressSkipsOnlyTheRangeThatDoesNotShrink(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	res, orig := c.compress("m00006–m00007 tiny\n"+okSummary+"\nm00008–m00010 answer\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00008–m00010 → 1 block(s), ~") || len(orig) != 1 || orig["b1"] == nil ||
		!strings.Contains(res, "\nSkipped m00006–m00007 — no net shrink: its summary (~") || !strings.Contains(res, "Do not resend it; it can be folded later only as part of a larger range.") {
		t.Fatalf("result: %s", res)
	}
	if got := shape(c.view()); got != "m00001 t1 m00003 t2 m00005 found it m00007 b1: m00008–m00010 m00011 t4 m00013" || len(st.Blocks) != 1 || st.NextBlock != 2 {
		t.Fatalf("only the shrinking range must fold: %s (blocks=%d next=%d)", got, len(st.Blocks), st.NextBlock)
	}
	// 건너뛴 구간은 자리를 차지하지 않는다: m00002 는 짝(m00003)까지 넓어졌다가 건너뛰어지고, 뒤 구간이 그 짝을 다시 품는다.
	msgs := story()
	msgs[2], msgs[4] = toolRes("t1", 10), toolRes("t2", 6000)
	c = newTestConv(t, freshState(t), msgs)
	res, _ = c.compress("m00002–m00002 tiny\n"+okSummary+"\nm00003–m00005 rest\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00005 → 1 block(s), ~") || !strings.Contains(res, "\nSkipped m00002–m00003 (requested as m00002–m00002) — no net shrink") || strings.Contains(res, "overlaps") {
		t.Fatalf("a skipped range must not block a later one: %s", res)
	}
}

// 구간이 보호 메시지에서 끊기면 결과가 어디서 끊겼고 무엇이 남았는지 알려준다. 대화 중간의 system 알림도 보호 메시지다.
func TestCompressSaysWhereARangeWasCut(t *testing.T) {
	st := freshState(t)
	// m00006 자리에 system 알림: m00002–m00005 | m00006 system | m00007 found it … m00011 answer two
	c := newTestConv(t, st, slices.Insert(story(), 5, `{"role":"system","content":[{"type":"text","text":"the date changed"}]}`))
	res, _ := c.compress("m00002–m00011 everything\n"+okSummary, now)
	want := "Excluded 1 protected message(s) from m00002–m00011 — they stay visible; do not target them in another compress call. " +
		"The range was cut at protected system notice m00006: it now covers only m00002–m00005, and m00007–m00011 after it stays unfolded — send that part as its own range to fold it."
	if !strings.HasPrefix(res, "[Compressed m00002–m00005 → 1 block(s), ~") || !strings.Contains(res, "\n"+want+"\n") {
		t.Fatalf("result:\n%s\nwant note:\n%s", res, want)
	}
	// 잘린 조각이 줄지 않으면 건너뛰고, 요청한 구간의 무엇이 남은 것인지 적는다. 호출은 실패가 아니다.
	st = freshState(t)
	// m00006 found it, m00007 second question | m00008 system | m00009 use t3 …
	c = newTestConv(t, st, slices.Insert(story(), 7, `{"role":"system","content":[{"type":"text","text":"note"}]}`))
	res, orig := c.compress("m00006–m00011 the answer\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compression no-op: nothing was folded and nothing failed.]\nExcluded 1 protected message(s) from m00006–m00011") ||
		!strings.Contains(res, "cut at protected system notice m00008: it now covers only m00006–m00007, and m00009–m00011 after it stays unfolded") ||
		!strings.Contains(res, "\nSkipped m00006–m00007 (requested as m00006–m00011) — no net shrink") || orig != nil || len(st.Blocks) != 0 {
		t.Fatalf("result:\n%s", res)
	}
	// 끝의 보호 구역에서 끊긴 경우: 잘린 뒤가 합계 한도에 걸려 실패해도 왜 작아졌는지 같이 돌려준다.
	st = freshState(t)
	c = newTestConv(t, st, story())
	c.prot[3] = true // m00004 를 보호 메시지로 본다
	if res, _ = c.compress("m00002–m00010 everything\n"+okSummary, now); !strings.HasPrefix(res, "[Compression FAILED: total compressible content too small (") ||
		!strings.Contains(res, "Nothing was folded.]\nExcluded 1 protected message(s) from m00002–m00010") || !strings.Contains(res, "cut at protected message m00004: it now covers only m00002–m00003, and m00005–m00010 after it stays unfolded") {
		t.Fatalf("result:\n%s", res)
	}
}

func TestCompressBatchAndSeparators(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	// 한 호출에 두 구간. 뒤 구간은 번호가 뒤집혀 있고 구분자가 다르다.
	res, orig := c.compress("m00002 to m00006 first\n"+okSummary+"\nM00010..m00007\n# Second topic\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00006, m00007–m00010 → 2 block(s)") || len(orig) != 2 {
		t.Fatalf("result: %s", res)
	}
	if got := shape(c.view()); got != "m00001 b1: m00002–m00006 b2: m00007–m00010 m00011 t4 m00013" {
		t.Fatalf("view: %s", got)
	}
	if st.Blocks[1].Topic != "Second topic" {
		t.Fatalf("topic falls back to the summary's first line: %q", st.Blocks[1].Topic)
	}
	// 번호는 안 겹쳐도 넓힌 구간이 겹치면 건너뛴다(m00005 는 t2 의 결과라 호출 m00004 까지 넓어진다).
	c = newTestConv(t, freshState(t), story())
	res, _ = c.compress("m00002–m00004 calls\n"+okSummary+"\nm00005–m00009 rest\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00005 → 1 block(s)") || !strings.Contains(res, "Skipped m00005–m00009") {
		t.Fatalf("overlap after widening: %s", res)
	}
	// 줄바꿈을 글자 그대로(\n) 보낸 호출도 받는다.
	st2 := freshState(t)
	c2 := newTestConv(t, st2, story())
	if res, _ := c2.compress(`m00002–m00006 first\n`+okSummary, now); !strings.HasPrefix(res, "[Compressed m00002–m00006") {
		t.Fatalf("escaped newline: %s", res)
	}
}

// 요약 본문에는 구간 번호로 시작하는 줄이 올 수 있다(규칙 글이 앵커로 번호를 적으라고 한다).
// 이미 나온 구간과 겹치는 번호는 새 머리줄이 아니라 그 요약의 일부다.
func TestCompressSummaryMayQuoteRanges(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	body := okSummary + "\nm00003–m00004 tried ls twice, second run was the useful one\n- m00005: the listing itself"
	res, _ := c.compress("m00002–m00006 exploring\n"+body+"\nm00008–m00010 second\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00006, m00008–m00010 → 2 block(s)") || strings.Contains(res, "Skipped") {
		t.Fatalf("result: %s", res)
	}
	if st.Blocks[0].Summary != body || st.Blocks[1].Summary != okSummary {
		t.Fatalf("the quoted range must stay inside the first summary:\n%q", st.Blocks[0].Summary)
	}
}

func TestProtectedZoneAndPairs(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	var prot []int
	for i, p := range c.prot {
		if p {
			prot = append(prot, c.msgs[i].ref)
		}
	}
	if !slices.Equal(prot, []int{1, 11, 12, 13}) {
		t.Fatalf("protected: %v", prot)
	}

	// 최근 구역이 5,000 토큰에 못 미치면 더 뒤로 넓어진다(이 대화는 전부 합쳐도 5,000 토큰이 안 된다).
	msgs := story()
	msgs[12] = toolRes("t4", 400)
	c = newTestConv(t, freshState(t), msgs)
	prot = nil
	for i, p := range c.prot {
		if p {
			prot = append(prot, c.msgs[i].ref)
		}
	}
	if !slices.Equal(prot, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}) {
		t.Fatalf("small tail must extend the zone back to 5,000 tokens: %v", prot)
	}

	// 최근 3개의 경계가 도구 호출과 결과 사이에 걸리면 호출까지 보호한다(m00009 가 t3 의 결과, m00008 이 호출).
	msgs = append(story()[:10], userText(strings.Repeat("q", 24000)))
	c = newTestConv(t, freshState(t), msgs)
	prot = nil
	for i, p := range c.prot {
		if p {
			prot = append(prot, c.msgs[i].ref)
		}
	}
	if !slices.Equal(prot, []int{1, 8, 9, 10, 11}) {
		t.Fatalf("a protected tool result must protect its call: %v", prot)
	}

	// system 역할 메시지는 접지 않고, 구간은 거기서 잘린다.
	msgs = story()
	msgs = slices.Insert(msgs, 6, `{"role":"system","content":[{"type":"text","text":"mid conversation note"}]}`)
	c = newTestConv(t, freshState(t), msgs)
	res, _ := c.compress("m00002–m00011 x\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00002–m00006 → 1 block(s)") {
		t.Fatalf("range must stop at the system message: %s", res)
	}
	if v := c.view(); string(v[2]) != msgs[6] {
		t.Fatalf("system message must pass byte for byte: %s", v[2])
	}

	// system 바로 뒤 assistant 에서는 접기를 시작하지 않는다: 요약(user)이 system 뒤에 오면 API 가 400 을 낸다.
	msgs = slices.Insert(story(), 3, `{"role":"system","content":[{"type":"text","text":"note"}]}`)
	c = newTestConv(t, freshState(t), msgs)
	res, _ = c.compress("m00005–m00011 x\n"+okSummary, now)
	if !strings.HasPrefix(res, "[Compressed m00007–m00011 → 1 block(s)") {
		t.Fatalf("range must not start right after the system message: %s", res)
	}
	// 이미 저장된 그런 블록도 적용하지 않는다.
	c.st.Blocks = append(c.st.Blocks, &blockRec{ID: "b9", Members: []int{5, 6}, Summary: okSummary, Active: true})
	c.refresh()
	if v := c.view(); string(v[4]) != msgs[4] {
		t.Fatalf("assistant after system must stay: %s", v[4])
	}
}

func TestDecompressFallsBackToStoredOriginals(t *testing.T) {
	st := freshState(t)
	c := newTestConv(t, st, story())
	_, orig := c.compress("m00002–m00006 exploring\n"+okSummary, now)

	// 같은 세션의 다른 대화(서브에이전트 등): 블록은 적용되지 않고, decompress 는 보관본을 글로 돌려준다.
	other := newTestConv(t, st, []string{userText("another task"), asstText("ok")})
	if other.folded() || shape(other.view()) != "m00014 ok" {
		t.Fatalf("a block must not apply to another conversation: %s", shape(other.view()))
	}
	noFile := func(string, string) string { return "" }
	res, changed := other.decompress("b1", false, func(id string) (json.RawMessage, error) { return orig[id], nil }, noFile)
	if changed || !st.Blocks[0].Active || !strings.HasPrefix(res, "[Block b1 content — 5 message(s)") ||
		!strings.Contains(res, "[assistant]\ntool_use Bash: {\"command\":\"ls\"}") || !strings.Contains(res, "tool_result: xxx") {
		t.Fatalf("stored originals: %.300s", res)
	}
	res, _ = other.decompress("b1", false, func(string) (json.RawMessage, error) { return nil, errors.New("gone") }, noFile)
	if !strings.Contains(res, "Stored summary follows.]\n"+okSummary) {
		t.Fatalf("missing originals fall back to the summary: %s", res)
	}
	// 다른 대화의 블록은 이 대화에 되돌려 놓을 수 없다.
	if res, changed := other.decompress("b1", true, nil, nil); changed || !st.Blocks[0].Active || !strings.HasPrefix(res, "[decompress FAILED: block b1 belongs to another conversation") {
		t.Fatalf("restore from another conversation: %s", res)
	}
}

func TestFoldedViewOverHTTP(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, sseOK)
	send(t, px, convo(story()...))

	// 상태 파일에 블록을 하나 만들어 둔다(F4 의 도구 고리가 하는 일).
	path := filepath.Join(dir, testSID+".json")
	st, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestConv(t, st, story())
	if res, _ := c.compress("m00002–m00006 exploring\n"+okSummary, now); !strings.HasPrefix(res, "[Compressed") {
		t.Fatal(res)
	}
	if err := st.save(path); err != nil {
		t.Fatal(err)
	}

	next := append(story(), asstText("done"), userText("fourth question"))
	send(t, px, convo(next...))
	body := up.seen()[1].Body
	got := sentMessages(t, body)
	if len(got) != 11 || !strings.Contains(got[1], "section b1: m00002–m00006] — exploring") || strings.Contains(body, `"id":"t1"`) {
		t.Fatalf("folded request: %d messages\n%.400s", len(got), body)
	}
	// 접은 지점 앞쪽은 턴이 바뀌어도 같은 바이트.
	before := sentMessages(t, up.seen()[0].Body)
	if got[0] != before[0] || got[2] != before[6] {
		t.Fatalf("prefix before the fold changed:\n%s\n%s", got[0], before[0])
	}

	// 도구 없는 요청: 접힌 대화와 같은 기록이면 같은 모습으로, 아니면 손대지 않는다.
	toolless := `{"model":"m","messages":[` + strings.Join(story(), ",") + `]}`
	send(t, px, toolless)
	if got := sentMessages(t, up.seen()[2].Body); len(got) != 9 || !strings.Contains(got[1], "section b1") {
		t.Fatalf("tool-less request sharing the folded history: %d messages", len(got))
	}
	unrelated := `{"model":"m","messages":[{"role":"user","content":"name this chat"}]}`
	send(t, px, unrelated)
	if up.seen()[3].Body != unrelated {
		t.Fatalf("unrelated tool-less request changed: %s", up.seen()[3].Body)
	}
	if st, _ := loadState(path); st.Next != 16 {
		t.Fatalf("tool-less requests must not take numbers: next=%d", st.Next)
	}
}
