package fold

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxBody = 64 << 20 // Anthropic 의 요청 한도(32MB)보다 넉넉하게

const (
	compressTool   = "compress"
	decompressTool = "decompress"
)

// Claude Code 가 요청에 붙이는 헤더. 이름과 뜻은 bili src/session-id.ts(claudeSubagentAgentId)가 실물 요청으로 확인한 것이다.
const (
	classHeader  = "X-Claude-Code-Request-Class" // main, subagent, workflow, compaction, auxiliary, side_reply
	agentHeader  = "X-Claude-Code-Agent-Id"
	parentHeader = "X-Claude-Code-Parent-Agent-Id"
)

// 본 대화의 system 에는 이 머리말로 시작하는 블록이 늘 있다(bili MAIN_SYSTEM_PREFIXES).
var mainSystemPrefixes = []string{"You are Claude Code", "You are an interactive agent"}

// subagentOf 는 서브에이전트 요청이면 그 에이전트 ID, 아니면 "". 서브에이전트는 본 대화와 세션 ID 가 같다.
// 판정은 bili 와 같다: 요청 종류 헤더가 있으면 그대로 믿고, 없으면 에이전트 헤더가 있으면서 system 에 본 대화의
// 머리말이 없을 때만 서브에이전트로 본다. 본 대화도 둘째 요청부터 agent-id 를 달고 오므로 헤더만으로는 가를 수 없다.
func subagentOf(h http.Header, system json.RawMessage) string {
	id := cmp.Or(strings.TrimSpace(h.Get(agentHeader)), strings.TrimSpace(h.Get(parentHeader)))
	switch class := strings.TrimSpace(h.Get(classHeader)); {
	case class == "subagent":
		return cmp.Or(id, class)
	case class == "main" || id == "":
		return ""
	}
	// system 은 문자열이거나 text 블록 배열이다.
	type sysBlock struct {
		Text string `json:"text"`
	}
	blocks := make([]sysBlock, 1)
	if json.Unmarshal(system, &blocks[0].Text) != nil {
		json.Unmarshal(system, &blocks)
	}
	for _, b := range blocks {
		for _, p := range mainSystemPrefixes {
			if strings.HasPrefix(strings.TrimLeft(b.Text, " \t\r\n"), p) {
				return ""
			}
		}
	}
	return id
}

// messages 는 세션 ID 가 붙은 POST /v1/messages 를 처리한다. 다시 쓸 수 없거나 다시 쓰다 실패하면
// 받은 본문 그대로 넘긴다: 접기가 고장 나도 대화는 이어져야 한다.
func (s *Server) messages(w http.ResponseWriter, r *http.Request, sid string, observe bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, "baton-fold: could not read the request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxBody {
		http.Error(w, "baton-fold: request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	p, err := s.rewrite(sid, body, r.Header, observe)
	if err != nil {
		s.logf("fold %s: %v; request passed through unchanged", sid, err)
	}
	if p != nil && p.loop {
		s.converse(w, r, sid, p)
		return
	}
	if p != nil {
		body = p.body
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	s.proxy.ServeHTTP(w, r)
}

// rewrite 는 상류로 보낼 요청을 만든다. nil 이면 손대지 않는다. observe 면 같은 판정을 하되 본문은 받은 그대로
// 두고(p.body == body), 응답의 사용량과 "쪽지를 붙였을 것인지"만 기록하게 한다.
func (s *Server) rewrite(sid string, body []byte, h http.Header, observe bool) (p *plan, err error) {
	defer func() {
		if r := recover(); r != nil {
			p, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	top, perr := parseObj(body)
	if perr != nil {
		return nil, nil
	}
	rawMsgs, ok := top.get("messages")
	if _, threaded := top.get("thread"); !ok || threaded {
		return nil, nil // 서버 쪽 스레드는 새 메시지만 실려 온다: 접을 대상이 없다
	}
	msgs, perr := parseMessages(rawMsgs)
	if perr != nil || len(msgs) == 0 {
		return nil, nil
	}
	nTools, clash := clientTools(top)
	if clash {
		return nil, nil
	}
	system, _ := top.get("system")
	if agent := subagentOf(h, system); agent != "" {
		// 서브에이전트의 대화는 짧게 끝난다: 규칙 글과 도구를 실으면 요청마다 부담만 는다. 번호도 주지 않는다.
		s.logUsage(sid, usageRec{Skip: "subagent", Agent: agent})
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.statePath(sid)
	st, err := loadState(path)
	if err != nil {
		return nil, err
	}
	// 도구 없는 요청(제목 짓기, 한도 확인 같은 곁가지)에는 새 번호를 주지 않는다. 다만 접힌 대화와 같은 기록을
	// 실어 온 요청이면 같은 모습으로 접어 보낸다: 본 대화가 들어가는 창을 넘기지 않게.
	minted := st.number(msgs, nTools > 0)
	c := newConv(msgs, st)
	if observe {
		c.unfold() // 관찰 모드는 접은 구간도 펴서 보낸다: 크기와 접을 양을 보낸 그대로 잰다
	}
	if nTools == 0 && !c.folded() {
		return nil, nil
	}
	p = &plan{msgs: msgs, lane: msgs[0].hash, est: c.est(), rec: usageRec{Lane: msgs[0].hash, Model: top.str("model")}}
	p.rec.measure(c)
	view := c.view()
	// 도구와 규칙은 응답을 가로챌 수 있는 요청(도구가 있는 스트리밍)에만 끼운다. 쪽지도 그때만.
	if stream, _ := top.get("stream"); nTools > 0 && string(bytes.TrimSpace(stream)) == "true" {
		p.loop = true
		tools, _ := top.get("tools")
		top.set("tools", withTools(tools))
		top.set("system", withRules(system))
		ln := st.lane(p.lane)
		before, plain := *ln, len(view)
		view = c.withNudge(view, ln, windowOf(h))
		minted, p.rec.Nudge = minted || *ln != before, len(view) > plain
	}
	if minted {
		// 저장하지 못한 번호는 쓰지 않는다: 다음 턴에 다른 번호가 나가면 모델이 본 번호와 어긋난다.
		if err := st.save(path); err != nil {
			return nil, err
		}
	}
	if observe {
		p.rec.Mode, p.body = "observe", body
		return p, nil
	}
	top.set("messages", joinArr(view))
	p.top, p.body = top, top.bytes()
	return p, nil
}

// clientTools 는 클라이언트 도구 수와, 우리 도구와 이름이 겹치는지를 돌려준다.
func clientTools(top obj) (n int, clash bool) {
	raw, _ := top.get("tools")
	var tools []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &tools) != nil {
		return 0, false
	}
	for _, t := range tools {
		if t.Name == compressTool || t.Name == decompressTool {
			clash = true
		}
	}
	return len(tools), clash
}
