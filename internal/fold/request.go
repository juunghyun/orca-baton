package fold

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

const maxBody = 64 << 20 // Anthropic 의 요청 한도(32MB)보다 넉넉하게

const (
	compressTool   = "compress"
	decompressTool = "decompress"
)

// messages 는 세션 ID 가 붙은 POST /v1/messages 를 처리한다. 다시 쓸 수 없거나 다시 쓰다 실패하면
// 받은 본문 그대로 넘긴다: 접기가 고장 나도 대화는 이어져야 한다.
func (s *Server) messages(w http.ResponseWriter, r *http.Request, sid string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, "baton-fold: could not read the request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxBody {
		http.Error(w, "baton-fold: request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	p, err := s.rewrite(sid, body, windowOf(r.Header))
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

// rewrite 는 상류로 보낼 요청을 만든다. nil 이면 손대지 않는다.
func (s *Server) rewrite(sid string, body []byte, window int) (p *plan, err error) {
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
	if nTools == 0 && !c.folded() {
		return nil, nil
	}
	p = &plan{msgs: msgs, lane: msgs[0].hash, est: c.est()}
	view := c.view()
	// 도구와 규칙은 응답을 가로챌 수 있는 요청(도구가 있는 스트리밍)에만 끼운다. 쪽지도 그때만.
	if stream, _ := top.get("stream"); nTools > 0 && string(bytes.TrimSpace(stream)) == "true" {
		p.loop = true
		tools, _ := top.get("tools")
		top.set("tools", withTools(tools))
		system, _ := top.get("system")
		top.set("system", withRules(system))
		ln := st.lane(p.lane)
		before := *ln
		view = c.withNudge(view, ln, window)
		minted = minted || *ln != before
	}
	if minted {
		// 저장하지 못한 번호는 쓰지 않는다: 다음 턴에 다른 번호가 나가면 모델이 본 번호와 어긋난다.
		if err := st.save(path); err != nil {
			return nil, err
		}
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
