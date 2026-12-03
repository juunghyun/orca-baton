package fold

import (
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// longStory 는 질문 하나에 도구 호출 하나씩인 대화. 도구 결과 하나가 size 글자(= size/4 토큰)다.
func longStory(turns, size int) []string {
	var out []string
	for i := 1; i <= turns; i++ {
		id := fmt.Sprintf("u%d", i)
		out = append(out, userText(fmt.Sprintf("question %d", i)), asstUse(id), toolRes(id, size))
	}
	return out
}

// nudgeOf 는 상류가 받은 본문에서 쪽지 메시지를 찾는다(없으면 -1).
func nudgeOf(t *testing.T, body string) (at int, text string) {
	t.Helper()
	for i, m := range sentMessages(t, body) {
		if strings.HasPrefix(m, `{"role":"user","content":[{"type":"text","text":"<system-reminder>\n[fold] `) {
			return i, m
		}
	}
	return -1, ""
}

func TestNudgeListsCandidatesOnce(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, sseOK)
	// 12턴 × 10K 토큰 = 약 120K: 20만 창의 45%(90K)를 넘고, 접을 수 있는 양도 50K 를 넘는다.
	msgs := longStory(12, 40000)
	tail := `{"role":"system","content":[{"type":"text","text":"side note","cache_control":{"type":"ephemeral"}}]}`
	send(t, px, convo(append(msgs, tail)...))
	sent := sentMessages(t, up.seen()[0].Body)
	at, text := nudgeOf(t, up.seen()[0].Body)
	// 자리: 마지막 user 메시지 뒤, 끝에 붙은 system 역할 메시지 앞. 그 밖의 메시지는 쪽지가 없을 때와 같은 바이트.
	if at != len(sent)-2 || sent[len(sent)-1] != tail || !strings.Contains(sent[at-1], "m00036</fold-ref>") {
		t.Fatalf("nudge position %d of %d", at, len(sent))
	}
	for _, want := range []string{
		`Compressible ranges (11, oldest first):\n  m00002–m00003  2 msgs  10.0K [tool 100% | text 0%]\n  m00004–m00006  3 msgs  10.0K [tool 100% | text 0%] · 1 user msg\n`,
		`  m00031–m00033  3 msgs  10.0K [tool 100% | text 0%] · 1 user msg\n\n💡 If you compress, fold the ranges you keep in ONE call`,
		"Write the summary ONLY as the `compress` tool's `content` argument.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("nudge lacks %q:\n%s", want, text)
		}
	}
	// 창 사용 비율은 적지 않는다: % 는 구간의 도구·글 구성에만 나온다.
	if rest := regexp.MustCompile(`\[tool \d+% \| text \d+%\]`).ReplaceAllString(text, ""); strings.Contains(rest, "%") || strings.Contains(text, "m00001") || strings.Contains(text, "m00034") {
		t.Fatalf("nudge must not carry a usage percentage or protected messages:\n%s", text)
	}

	// 쪽지는 그 요청에만 붙는다. 같은 대화가 조금 자란 다음 요청에는 없고, 앞쪽 바이트는 그대로다.
	grown := append(append([]string{}, msgs...), asstText("done"), userText("question 13"))
	send(t, px, convo(grown...))
	if at, _ := nudgeOf(t, up.seen()[1].Body); at != -1 {
		t.Fatal("nudge must not repeat without new growth")
	}
	if again := sentMessages(t, up.seen()[1].Body); strings.Join(again[:36], ",") != strings.Join(sent[:36], ",") {
		t.Fatal("messages before the nudge must keep their bytes on the next turn")
	}
	// 무시된 쪽지는 22,500 토큰이 더 자라면 다시 보인다.
	grown = append(grown, asstUse("g1"), toolRes("g1", 100000))
	send(t, px, convo(grown...))
	if at, text := nudgeOf(t, up.seen()[2].Body); at == -1 || !strings.Contains(text, "Compressible ranges (12, oldest first)") {
		t.Fatalf("nudge must come back after growth: %s", text)
	}

	// assistant 로 끝나는 요청에는 붙이지 않는다. 1M 창에서는 120K 가 기준(45% 와 150K 중 작은 쪽)에 못 미친다.
	px2, up2 := newProxy(t, sseOK)
	send(t, px2, convo(append(msgs, asstText("prefill"))...))
	do(t, "POST", px2.URL+"/v1/messages", convo(msgs...), "X-Claude-Code-Session-Id", "big-window", "Anthropic-Beta", "oauth-2025-04-20,context-1m-2025-08-07")
	for i, r := range up2.seen() {
		if at, _ := nudgeOf(t, r.Body); at != -1 {
			t.Fatalf("request %d must not carry a nudge", i)
		}
	}
	// 창이 커도 150K 부터는 보인다: 45% 를 기다리면 1M 창에서는 45만까지 요청마다 그만큼을 다시 읽는다.
	do(t, "POST", px2.URL+"/v1/messages", convo(longStory(16, 40000)...), "X-Claude-Code-Session-Id", "big-window-full", "Anthropic-Beta", "context-1m-2025-08-07")
	if at, _ := nudgeOf(t, up2.seen()[2].Body); at == -1 {
		t.Fatal("a 1M window must be nudged from 150K on")
	}
	t.Setenv("BATON_FOLD_WINDOW", "100000")
	do(t, "POST", px2.URL+"/v1/messages", convo(longStory(6, 40000)...), "X-Claude-Code-Session-Id", "small-window")
	if at, _ := nudgeOf(t, up2.seen()[3].Body); at == -1 {
		t.Fatal("BATON_FOLD_WINDOW must override the window size")
	}
}

func TestNudgeFollowsUpstreamUsage(t *testing.T) {
	dir := t.TempDir()
	call := compressInput("m00002–m00018 six turns of exploring\n" + okSummary)
	px, up := newProxyIn(t, dir, script(
		// 1) 추정으로는 70K 인데 상류는 150K 라고 알려준다(시스템 프롬프트와 도구 정의가 크다).
		msgStart("msg_1", 150000)+textBlk(0, "ok")+msgEnd("end_turn", 2),
		// 2) 쪽지를 본 모델이 접는다. 3) 접은 뒤의 재요청.
		msgStart("msg_2", 151000)+toolBlk(0, "toolu_c1", "compress", call)+msgEnd("tool_use", 9),
		msgStart("msg_3", 92000)+textBlk(0, "folded")+msgEnd("end_turn", 2),
		msgStart("msg_4", 93000)+textBlk(0, "ok")+msgEnd("end_turn", 2),
	))
	msgs := longStory(7, 40000)
	send(t, px, convo(msgs...))
	if at, _ := nudgeOf(t, up.seen()[0].Body); at != -1 {
		t.Fatal("70K estimated is under 45% of the window: no nudge yet")
	}
	// 다음 요청: 추정은 여전히 90K 아래지만 usage(150K + 늘어난 만큼)로 판정한다.
	msgs = append(msgs, asstText("done"), userText("question 8"))
	_, stream := send(t, px, convo(msgs...))
	if at, text := nudgeOf(t, up.seen()[1].Body); at == -1 || !strings.Contains(text, "Compressible ranges (6, oldest first)") {
		t.Fatalf("usage reported by upstream must trigger the nudge: %s", text)
	}
	if blocks, _ := readTurn(t, stream); len(blocks) != 2 || !strings.HasPrefix(blocks[0].text, "\n📦 [fold] Compressed m00002–m00018 → 1 block(s), ~60.0K tokens saved.") {
		t.Fatalf("client stream: %q", blocks)
	}
	// 재요청에는 쪽지가 없다. 접은 뒤 기준은 지워지고, 크기 기록은 마지막 응답의 것이다.
	if at, _ := nudgeOf(t, up.seen()[2].Body); at != -1 || len(sentMessages(t, up.seen()[2].Body)) != 9 {
		t.Fatalf("follow-up must carry the folded history without the nudge: %d messages", len(sentMessages(t, up.seen()[2].Body)))
	}
	st, err := loadState(filepath.Join(dir, testSID+".json"))
	if err != nil || len(st.Lanes) != 1 {
		t.Fatalf("state: %+v %v", st, err)
	}
	for _, ln := range st.Lanes {
		if ln.Input != 92040 || ln.Shown != 0 || ln.Est < 10000 || ln.Est > 12000 {
			t.Fatalf("lane after the fold: %+v", ln)
		}
	}
	// 접고 나면 접을 것이 다시 쌓일 때까지 조용하다.
	msgs = append(msgs, asstText("folded"), userText("question 9"))
	send(t, px, convo(msgs...))
	if at, _ := nudgeOf(t, up.seen()[3].Body); at != -1 {
		t.Fatal("no nudge right after a fold")
	}
}

func TestWindowOf(t *testing.T) {
	h := http.Header{}
	if windowOf(h) != 200000 {
		t.Fatal("default window")
	}
	h.Add("Anthropic-Beta", "claude-code-20250219")
	h.Add("Anthropic-Beta", "context-1m-2025-08-07")
	if windowOf(h) != 1000000 {
		t.Fatal("context-1m beta")
	}
}
