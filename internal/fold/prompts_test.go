package fold

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRulesAreAppendedBehindTheClientSystem(t *testing.T) {
	// 안내문의 한도는 compress 가 실제로 쓰는 상수와 같아야 한다.
	limits := fmt.Sprintf("a summary is %d to %d characters and must be smaller than the range it replaces; the ranges of one call must hold at least %d characters together",
		minSummaryChars, maxSummaryChars, minRangeChars)
	for _, want := range []string{"FOLD TAGS\n", limits, "Compression Philosophy:\n", "\nHOW TO COMPRESS\n", "KEEP VERBATIM", "Do not mimic the style of existing summaries in context; follow these rules."} {
		if !strings.Contains(rulesText, want) {
			t.Fatalf("rules prompt lacks %q", want)
		}
	}
	// 배열: cache_control 없는 새 마지막 블록. 클라이언트 블록은 공백까지 그대로.
	arr := `[{"type":"text","text":"a"},  {"type":"text","text":"b <c>","cache_control":{"type":"ephemeral"}}]`
	got := string(withRules(json.RawMessage(arr)))
	if !strings.HasPrefix(got, arr[:len(arr)-1]+`,{"type":"text","text":"CONTEXT FOLDING\n`) || !strings.HasSuffix(got, `follow these rules."}]`) {
		t.Fatalf("array system:\n%.200s", got)
	}
	// 문자열: 클라이언트 글(이스케이프 포함)을 그대로 두고 뒤에 잇는다.
	str := `"You are \"X\".\nBe brief."`
	got = string(withRules(json.RawMessage(str)))
	var s string
	if err := json.Unmarshal([]byte(got), &s); err != nil || s != "You are \"X\".\nBe brief.\n\n---\n\n"+rulesText || !strings.HasPrefix(got, str[:len(str)-1]) {
		t.Fatalf("string system: %v\n%.200s", err, got)
	}
	if str != `"You are \"X\".\nBe brief."` {
		t.Fatal("the client's bytes must not be written over")
	}
	for _, none := range []string{``, `null`, `""`} {
		if json.Unmarshal(withRules(json.RawMessage(none)), &s) != nil || s != rulesText {
			t.Fatalf("missing system (%q) must become the rules alone", none)
		}
	}
	// 매 턴 같은 바이트.
	if string(withRules(json.RawMessage(arr))) != string(withRules(json.RawMessage(arr))) {
		t.Fatal("rules must be byte-identical every turn")
	}
	var tools []map[string]any
	if err := json.Unmarshal(withTools(json.RawMessage(testTools)), &tools); err != nil || len(tools) != 3 || tools[1]["name"] != "compress" || tools[2]["name"] != "decompress" {
		t.Fatalf("tools: %v %v", err, tools)
	}
}

// Claude Code 2.1.334 가 실제로 보내는 모양(실측): system 은 블록 배열, messages 끝에 cache_control 을 단
// system 역할 메시지, 그 밖에 프록시가 모르는 최상위 키들. 모르는 것은 순서와 바이트를 그대로 둔다.
func TestClaudeCodeRequestShape(t *testing.T) {
	px, up := newProxy(t, sseOK)
	system := `[{"type":"text","text":"x-anthropic-billing-header: cc"},{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral","ttl":"1h"}}]`
	tail := `{"role":"system","content":[{"type":"text","text":"reminder","cache_control":{"type":"ephemeral"}}]}`
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]},` + tail + `],"system":` + system +
		`,"tools":` + testTools + `,"metadata":{"user_id":"u"},"max_tokens":128000,"thinking":{"type":"adaptive","display":"summarized"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"stream":true}`
	send(t, px, body)
	got := up.seen()[0].Body
	want := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"},` + tag("1", 1) + `]},` + tail + `],"system":` + system[:len(system)-1] + `,{"type":"text","text":"CONTEXT FOLDING\n`
	if !strings.HasPrefix(got, want) {
		t.Fatalf("head of the rewritten request\n got %.700s\nwant %s", got, want)
	}
	if !strings.HasSuffix(got, `"required":["blockId"]}}],"metadata":{"user_id":"u"},"max_tokens":128000,"thinking":{"type":"adaptive","display":"summarized"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"stream":true}`) || !json.Valid([]byte(got)) {
		t.Fatalf("tail of the rewritten request:\n%s", got[len(got)-400:])
	}
}
