package fold

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// usageLog 는 세션의 사용량 기록을 읽는다.
func usageLog(t *testing.T, dir, sid string) []usageRec {
	t.Helper()
	path := filepath.Join(dir, sid+".usage.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("usage log mode: %v", fi.Mode())
	}
	var out []usageRec
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var rec usageRec
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.T == "" {
			t.Fatalf("bad usage line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestUsageIsLoggedPerUpstreamResponse(t *testing.T) {
	dir := t.TempDir()
	px, _ := newProxyIn(t, dir, script(
		msgStart("msg_1", 900)+toolBlk(0, "toolu_c1", "compress", compressInput("m00002–m00006 exploring\n"+okSummary))+msgEnd("tool_use", 30),
		sse("message_start", `{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"cache_read_input_tokens":300,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":200},"output_tokens":1}}}`)+
			textBlk(0, "ok")+msgEnd("end_turn", 2),
	))
	send(t, px, convo(story()...))
	got := usageLog(t, dir, testSID)
	if len(got) != 2 {
		t.Fatalf("want one line per upstream response, got %+v", got)
	}
	// 첫 응답: 접기 전의 크기, 모델이 부른 compress.
	a := got[0]
	if a.Round != 1 || a.Model != "claude-x" || a.Lane == "" || a.Mode != "" || a.Input != 900 || a.CacheRead != 40 || a.CacheWrite != 0 || a.Output != 30 ||
		!slices.Equal(a.Calls, []string{"compress"}) || a.Blocks != 0 || a.Hidden != 0 || a.Mass < 2900 || a.Mass > 3200 || a.Est < 9000 {
		t.Fatalf("first response: %+v", a)
	}
	// 재요청: 접힌 뒤의 크기, 캐시 쓰기와 그중 1시간짜리.
	b := got[1]
	if b.Round != 2 || b.Input != 7 || b.CacheRead != 300 || b.CacheWrite != 200 || b.Write1h != 200 || b.Output != 2 || b.Calls != nil ||
		b.Blocks != 1 || b.Hidden < 1400 || b.Hidden > 1600 || b.Mass >= a.Mass || b.Est >= a.Est {
		t.Fatalf("follow-up: %+v", b)
	}
}

// 관찰 모드: 요청도 응답도 바이트 그대로 지나가고, 사용량과 "쪽지를 붙였을 것인지"만 남는다.
func TestObserveModeChangesNothing(t *testing.T) {
	dir := t.TempDir()
	reply := msgStart("msg_1", 150000) + sse("ping", `{"type":"ping"}`) + textBlk(0, "ok") + msgEnd("end_turn", 2)
	px, up := newProxyIn(t, dir, script(reply))
	body := convo(longStory(12, 40000)...) // 약 120K: 평소라면 쪽지가 붙는다
	_, stream := do(t, "POST", px.URL+ObservePath+"/v1/messages?beta=true", body, "X-Claude-Code-Session-Id", testSID)
	if got := up.seen()[0]; got.Body != body || got.URI != "/v1/messages?beta=true" || stream != reply {
		t.Fatalf("observe mode must pass the request and the response byte for byte: %s\n%.200s\n%s", got.URI, got.Body, stream)
	}
	got := usageLog(t, dir, testSID)
	if len(got) != 1 || got[0].Mode != "observe" || !got[0].Nudge || got[0].Input != 150000 || got[0].Output != 2 || got[0].Mass < 100000 || got[0].Blocks != 0 {
		t.Fatalf("usage: %+v", got)
	}

	// 접어 둔 세션도 관찰 모드에서는 받은 그대로 나간다.
	path := filepath.Join(dir, testSID+".json")
	st, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestConv(t, st, longStory(12, 40000))
	if res, _ := c.compress("m00002–m00009 early turns\n"+okSummary, now); !strings.HasPrefix(res, "[Compressed") || st.save(path) != nil {
		t.Fatalf("compress: %s", res)
	}
	do(t, "POST", px.URL+ObservePath+"/v1/messages", body, "X-Claude-Code-Session-Id", testSID)
	if got := usageLog(t, dir, testSID); up.seen()[1].Body != body || got[1].Blocks != 0 || got[1].Hidden != 0 {
		t.Fatalf("a folded session in observe mode: %+v", got[1])
	}
	send(t, px, body)
	if got := usageLog(t, dir, testSID); !strings.Contains(up.seen()[2].Body, "section b1: m00002–m00009]") || got[2].Mode != "" || got[2].Blocks != 1 || got[2].Hidden < 20000 {
		t.Fatalf("the same session without observe folds again: %+v", got[2])
	}

	// 다른 경로도 주소 머리만 떼고 넘긴다.
	do(t, "POST", px.URL+ObservePath+"/v1/messages/count_tokens", `{}`)
	if got := up.seen()[3]; got.URI != "/v1/messages/count_tokens" || got.Body != `{}` {
		t.Fatalf("other paths under the observe prefix: %s %s", got.URI, got.Body)
	}
}

func TestSubagentRequestsPassUntouched(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, sseOK)
	with := func(system string) string {
		return `{"model":"claude-x","stream":true,"system":` + system + `,"tools":` + testTools + `,"messages":[{"role":"user","content":"find it"}]}`
	}
	agent := with(`[{"type":"text","text":"You are a file search specialist."}]`)
	main := with(`[{"type":"text","text":"billing header"},{"type":"text","text":"\nYou are Claude Code, a CLI."}]`)
	cases := []struct {
		name, body string
		header     []string
		folds      bool
	}{
		{"agent header and an agent system prompt", agent, []string{"X-Claude-Code-Agent-Id", "a1"}, false},
		{"parent header alone", agent, []string{"X-Claude-Code-Parent-Agent-Id", "p1"}, false},
		{"request class says subagent", main, []string{"X-Claude-Code-Request-Class", "subagent"}, false},
		// 본 대화도 둘째 요청부터 agent-id 를 달고 온다: system 의 머리말로 가른다.
		{"main conversation with the agent header", main, []string{"X-Claude-Code-Agent-Id", "a1"}, true},
		{"main conversation, string system", with(`"You are an interactive agent that helps."`), []string{"X-Claude-Code-Agent-Id", "a1"}, true},
		{"request class says main", agent, []string{"X-Claude-Code-Agent-Id", "a1", "X-Claude-Code-Request-Class", "main"}, true},
		{"no agent header", agent, nil, true},
	}
	for i, c := range cases {
		sid := "sub-" + string(rune('a'+i))
		do(t, "POST", px.URL+"/v1/messages", c.body, append(c.header, "X-Claude-Code-Session-Id", sid)...)
		got := up.seen()[i].Body
		if folds := strings.Contains(got, `{"name":"compress",`) && strings.Contains(got, "m00001</fold-ref>"); folds != c.folds || (!c.folds && got != c.body) {
			t.Errorf("%s: folds=%v, want %v\n%.300s", c.name, folds, c.folds, got)
		}
		_, err := os.Stat(filepath.Join(dir, sid+".json"))
		if log := usageLog(t, dir, sid); (err == nil) != c.folds || len(log) != 1 || (log[0].Skip == "subagent") == c.folds {
			t.Errorf("%s: state written=%v, usage=%+v", c.name, err == nil, log)
		}
	}
	if a, p, cl := usageLog(t, dir, "sub-a")[0], usageLog(t, dir, "sub-b")[0], usageLog(t, dir, "sub-c")[0]; a.Agent != "a1" || p.Agent != "p1" || cl.Agent != "subagent" {
		t.Fatalf("agent ids: %q %q %q", a.Agent, p.Agent, cl.Agent)
	}
}
