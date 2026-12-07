package fold

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// maxRounds: 클라이언트 요청 하나에 상류 응답은 많아야 10개(bili MAX_LOOP_ROUNDS).
const maxRounds = 10

// plan 은 다시 쓴 요청 하나.
type plan struct {
	body []byte   // 상류로 보낼 본문
	loop bool     // 도구를 끼웠다: 응답에서 compress/decompress 를 가로챈다
	top  obj      // 다시 쓴 최상위. 재요청 때 messages 만 바꿔 넣는다
	msgs []*msg   // 번호를 붙인 원본 대화
	lane string   // 이 대화의 크기 기록 키(첫 메시지 해시)
	est  int      // body 에 실은 대화의 추정 토큰
	rec  usageRec // 사용량 기록에 남길 요청 쪽 값. 재요청 때 followUp 이 크기를 고친다
}

// turn 은 클라이언트 요청 하나에 대한 응답. 상류 응답 여러 개를 Anthropic 형식의 스트림 하나로 이어 붙인다:
// message_start 는 한 번, 블록 index 는 빈틈없이 이어지고, message_delta·message_stop 은 끝에 한 번.
type turn struct {
	s     *Server
	w     http.ResponseWriter
	sid   string
	p     *plan
	next  int               // 클라이언트 쪽 다음 블록 index
	extra []json.RawMessage // 고리가 대화 뒤에 덧붙인 메시지(assistant 의 호출, user 의 결과)
}

// block 은 상류 응답의 content 블록 하나.
type block struct {
	start     obj // content_block_start 의 content_block
	typ       string
	client    int             // 클라이언트에 내보낸 index. 프록시가 실행할 도구 호출이면 -1
	text      strings.Builder // text, thinking, 또는 도구 입력 JSON 조각을 이은 것
	signature strings.Builder
	closed    bool
}

// round 는 상류 응답 하나를 흘려보내며 모은 것.
type round struct {
	blocks   map[int]*block
	order    []*block
	calls    []*block // 끝까지 받아 실행한 compress/decompress 호출
	results  []string
	realTool bool // 클라이언트가 실행할 도구 호출이 있다
	opaque   bool // 다시 보낼 수 없는 블록·조각이 있다(모르는 종류)
	failed   bool // 상류가 error 이벤트를 보냈다
	stopped  bool // message_stop 까지 받았다
	usage    obj  // message_start 의 usage
	delta    obj  // message_delta
	again    bool // 결과를 붙여 다시 물어야 한다
}

func (t *turn) write(b []byte) {
	t.w.Write(b)
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
}

// converse 는 요청을 보내고, 응답에 프록시 도구 호출만 있으면 실행 결과를 붙여 다시 묻기를 되풀이한다.
func (s *Server) converse(w http.ResponseWriter, r *http.Request, sid string, p *plan) {
	t := &turn{s: s, w: w, sid: sid, p: p}
	body, est := p.body, p.est
	for n := 1; ; n++ {
		res, err := s.send(r, body)
		if err != nil {
			if n == 1 {
				s.logf("fold %s: upstream request failed: %v", sid, err)
				http.Error(w, "baton-fold: upstream request failed: "+err.Error(), http.StatusBadGateway)
			} else {
				t.fail(nil, "the follow-up request failed: "+err.Error())
			}
			return
		}
		sse := res.StatusCode == http.StatusOK && strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream")
		if n == 1 {
			copyHeader(w.Header(), res.Header)
			w.WriteHeader(res.StatusCode)
			if !sse { // 오류나 스트림이 아닌 응답은 그대로 돌려준다
				io.Copy(w, res.Body)
				res.Body.Close()
				return
			}
		} else if !sse {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			t.fail(b, fmt.Sprintf("the follow-up request returned HTTP %d", res.StatusCode))
			return
		}
		rd := t.relay(res.Body, n == 1)
		res.Body.Close()
		s.recordUsage(sid, p.lane, rd.usage, est)
		p.rec.answered(n, rd)
		s.logUsage(sid, p.rec)
		p.rec.Nudge = false // 쪽지는 첫 요청에만 붙는다
		if !rd.again {
			// 재요청 응답이 도중에 끊겼으면 이어 붙인 스트림을 프록시가 끝맺는다. 첫 응답은 상류가 준 그대로다.
			switch {
			case n == 1 || rd.failed:
			case rd.delta == nil:
				t.fail(nil, "the follow-up response ended early")
			case !rd.stopped:
				t.write(sseEvent("message_stop", []byte(`{"type":"message_stop"}`)))
			}
			return
		}
		if n < maxRounds {
			t.extra = append(t.extra, rd.replay()...)
			if body, est, err = s.followUp(sid, p, t.extra); err == nil {
				continue
			}
			s.logf("fold %s: %v; ending the turn", sid, err)
		}
		// 한도에 닿았거나 다시 물을 수 없다: 받은 데까지로 턴을 정상 종료한다.
		t.write(rd.closing("end_turn", true))
		t.write(sseEvent("message_stop", []byte(`{"type":"message_stop"}`)))
		return
	}
}

// relay 는 상류 응답 하나를 클라이언트로 흘린다. 프록시 도구 호출 블록은 내보내지 않고, 끝나는 자리에서
// 실행한 뒤 영수증 text 블록으로 바꿔 내보낸다. 나머지 블록은 오는 대로 바로 보낸다.
func (t *turn) relay(body io.Reader, first bool) *round {
	rd := &round{blocks: map[int]*block{}}
	in := &sseReader{bufio.NewReaderSize(body, 64<<10)}
	for {
		ev, err := in.next()
		// 중간에 끊긴 이벤트: 첫 응답이면 상류가 준 그대로 넘기고, 재요청 응답이면 버린다(뒤에 붙일 이벤트가 깨진다).
		if ev != nil && (err == nil || first) {
			t.handle(rd, ev, first)
		}
		if err != nil {
			return rd
		}
	}
}

func (t *turn) handle(rd *round, ev *event, first bool) {
	d, err := parseObj(ev.data)
	if err != nil {
		t.write(ev.raw)
		return
	}
	idx := d.int("index")
	b := rd.blocks[idx]
	switch typ := d.str("type"); {
	case typ == "message_start":
		rd.usage = d.sub("message").sub("usage")
		if first {
			t.write(ev.raw)
		}
	case typ == "content_block_start":
		cb := d.sub("content_block")
		b = &block{start: cb, typ: cb.str("type"), client: -1}
		rd.blocks[idx] = b
		rd.order = append(rd.order, b)
		// 도구를 끼워 보낸 요청에서만 가로챈다(관찰 모드는 top 이 없다: 아무것도 끼우지 않았다).
		if name := cb.str("name"); t.p.top != nil && b.typ == "tool_use" && (name == compressTool || name == decompressTool) {
			return
		}
		switch b.typ {
		case "tool_use":
			rd.realTool = true
		case "text", "thinking", "redacted_thinking":
		default:
			rd.opaque = true
		}
		b.client = t.next
		t.next++
		t.write(ev.reindex(d, idx, b.client))
	case typ == "content_block_delta" && b != nil:
		delta := d.sub("delta")
		switch delta.str("type") {
		case "text_delta":
			b.text.WriteString(delta.str("text"))
		case "thinking_delta":
			b.text.WriteString(delta.str("thinking"))
		case "signature_delta":
			b.signature.WriteString(delta.str("signature"))
		case "input_json_delta":
			if b.client < 0 { // 클라이언트 도구의 입력은 다시 보낼 일이 없다
				b.text.WriteString(delta.str("partial_json"))
			}
		default:
			rd.opaque = true
		}
		if b.client >= 0 {
			t.write(ev.reindex(d, idx, b.client))
		}
	case typ == "content_block_stop" && b != nil:
		b.closed = true
		if b.client >= 0 {
			t.write(ev.reindex(d, idx, b.client))
			return
		}
		name := b.start.str("name")
		res := t.s.runTool(t.sid, t.p, name, b.text.String())
		rd.calls, rd.results = append(rd.calls, b), append(rd.results, res)
		t.write(textBlockEvents(t.next, marker(name, res)))
		t.next++
	case typ == "message_delta":
		rd.delta = d
		toolStop := d.sub("delta").str("stop_reason") == "tool_use" && len(rd.calls) > 0 && !rd.realTool
		rd.again = toolStop && !rd.opaque
		switch {
		case rd.again: // 보류: 다시 물은 응답의 끝이 이 턴의 끝이 된다
		case toolStop: // 다시 보낼 수 없는 응답. 도구 호출 없이 tool_use 로 끝나면 클라이언트가 멈추므로 턴을 닫는다
			t.write(rd.closing("end_turn", !first))
		case first:
			t.write(ev.raw)
		default:
			t.write(rd.closing("", true))
		}
	case typ == "message_stop":
		rd.stopped = true
		if !rd.again {
			t.write(ev.raw)
		}
	default: // ping, error, 모르는 이벤트
		rd.failed = rd.failed || typ == "error"
		t.write(ev.raw)
	}
}

// closing 은 턴을 닫는 message_delta. stop 을 주면 stop_reason 을 바꾼다. 재요청을 거친 턴(merge)이면
// 마지막 상류 응답의 입력 usage 를 채운다: message_start 는 첫 응답 것만 나갔고, 클라이언트는 여기 값을 최종으로 본다.
func (rd *round) closing(stop string, merge bool) []byte {
	d := slices.Clone(rd.delta)
	if stop != "" {
		delta := d.sub("delta")
		delta.set("stop_reason", quote(stop))
		d.set("delta", delta.bytes())
	}
	if merge {
		u := d.sub("usage")
		for _, f := range rd.usage {
			if _, ok := u.get(f.key); !ok {
				u = append(u, f)
			}
		}
		d.set("usage", u.bytes())
	}
	return sseEvent("message_delta", d.bytes())
}

// replay 는 방금 받은 응답을 대화에 덧붙일 메시지 둘로 만든다: assistant 메시지(thinking 과 서명은 받은 값 그대로)와
// 호출마다 tool_result 를 담은 user 메시지.
func (rd *round) replay() []json.RawMessage {
	var blocks, results [][]byte
	for _, b := range rd.order {
		cb := slices.Clone(b.start)
		switch b.typ {
		case "text":
			if b.text.Len() == 0 {
				continue // 빈 text 블록은 API 가 거부한다
			}
			cb.set("text", quote(b.text.String()))
		case "thinking":
			if b.signature.Len() == 0 {
				continue // 서명 없는 thinking 은 다시 보낼 수 없다
			}
			cb.set("thinking", quote(b.text.String()))
			cb.set("signature", quote(b.signature.String()))
		case "tool_use":
			if !b.closed {
				continue
			}
			in := json.RawMessage(strings.TrimSpace(b.text.String()))
			if len(in) == 0 || !json.Valid(in) {
				in = json.RawMessage(`{}`)
			}
			cb.set("input", in)
		}
		blocks = append(blocks, cb.bytes())
	}
	for i, b := range rd.calls {
		results = append(results, bytes.Join([][]byte{[]byte(`{"type":"tool_result","tool_use_id":`), quote(b.start.str("id")),
			[]byte(`,"content":`), quote(rd.results[i]), []byte(`}`)}, nil))
	}
	return []json.RawMessage{
		bytes.Join([][]byte{[]byte(`{"role":"assistant","content":[`), bytes.Join(blocks, []byte(",")), []byte(`]}`)}, nil),
		bytes.Join([][]byte{[]byte(`{"role":"user","content":[`), bytes.Join(results, []byte(",")), []byte(`]}`)}, nil),
	}
}

// fail 은 이미 흘려보낸 스트림을 SSE error 이벤트로 끝낸다. 상류가 준 오류 본문이 있으면 그대로 싣는다.
func (t *turn) fail(upstream []byte, msg string) {
	t.s.logf("fold %s: %s", t.sid, msg)
	if d, err := parseObj(upstream); err == nil && d.str("type") == "error" {
		t.write(sseEvent("error", d.bytes()))
		return
	}
	t.write(sseEvent("error", bytes.Join([][]byte{[]byte(`{"type":"error","error":{"type":"api_error","message":`), quote("baton-fold: " + msg), []byte(`}}`)}, nil)))
}

// marker 는 클라이언트에 보이는 영수증 한 줄: 도구 결과의 첫 줄에서 대괄호를 벗긴 것(bili buildVisibilityMarker).
func marker(name, result string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(result), "\n")
	line = cut(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"), 300) // decompress 의 파일 경로가 잘리지 않을 길이
	icon := "📦"
	switch {
	case strings.Contains(line, "FAILED") && strings.Contains(line, "proxy"):
		icon = "❌" // 프록시 자체의 오류: 그 문구에는 모두 proxy 가 들어 있다(runTool)
	case strings.Contains(line, "FAILED"):
		icon = "⚠️" // 모델이 보낸 내용이 검증에 걸렸다
	case name == decompressTool:
		icon = "📤"
	}
	return "\n" + icon + " [fold] " + line + "\n"
}

// 상류로 넘기지 않는 요청 헤더. Accept-Encoding 을 빼면 Go 가 gzip 을 스스로 협상하고 풀어 준다(SSE 를 읽어야 한다).
var dropHeader = map[string]bool{"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Accept-Encoding": true, "Content-Length": true}

func copyHeader(dst, src http.Header) {
	for k, v := range src {
		if !dropHeader[k] {
			dst[k] = v
		}
	}
}

func (s *Server) send(r *http.Request, body []byte) (*http.Response, error) {
	u := s.upstream.JoinPath(r.URL.Path)
	u.RawQuery = r.URL.RawQuery
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	copyHeader(req.Header, r.Header) // 인증 헤더를 포함해 받은 그대로
	return s.client.Do(req)
}

// followUp 은 다시 물을 본문과 그 추정 토큰: 지금 상태로 접은 대화 + 고리가 덧붙인 메시지. 방금 접은 구간이 바로
// 반영된다. 쪽지는 다시 붙이지 않는다.
func (s *Server) followUp(sid string, p *plan, extra []json.RawMessage) ([]byte, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := loadState(s.statePath(sid))
	if err != nil {
		return nil, 0, err
	}
	st.number(p.msgs, false)
	c := newConv(p.msgs, st)
	p.rec.measure(c)
	est := c.est()
	for _, m := range extra {
		est += len(m) / 4
	}
	p.rec.Est = est
	top := slices.Clone(p.top)
	top.set("messages", joinArr(append(c.view(), extra...)))
	return top.bytes(), est, nil
}

// recordUsage 는 상류가 알려준 입력 크기를 남긴다(다음 요청의 쪽지 판정에 쓴다). 못 남겨도 대화에는 지장이 없다.
func (s *Server) recordUsage(sid, key string, usage obj, est int) {
	input := 0
	for _, k := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		input += max(0, usage.int(k))
	}
	if input == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.statePath(sid)
	st, err := loadState(path)
	if err != nil {
		return
	}
	ln := st.lane(key)
	ln.Input, ln.Est = input, est
	if err := st.save(path); err != nil {
		s.logf("fold %s: %v", sid, err)
	}
}

func (s *Server) originalPath(sid, blockID string) string {
	return filepath.Join(s.stateDir, sid+".d", blockID+".json")
}

// runTool 은 가로챈 도구 호출 하나를 실행하고 모델에게 돌려줄 결과 글을 만든다. 실패해도 글로 답한다.
func (s *Server) runTool(sid string, p *plan, name, input string) (result string) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("fold %s: %s panicked: %v", sid, name, r)
			result = "[" + name + " FAILED: internal error in the proxy. Nothing changed.]"
		}
	}()
	var args struct {
		Content json.RawMessage `json:"content"`
		BlockID any             `json:"blockId"`
		Restore any             `json:"restore"`
	}
	if strings.TrimSpace(input) != "" && json.Unmarshal([]byte(input), &args) != nil {
		return "[" + name + " FAILED: the tool arguments were not valid JSON. Nothing changed.]"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.statePath(sid)
	st, err := loadState(path)
	if err != nil {
		s.logf("fold %s: %v", sid, err)
		return "[" + name + " FAILED: the proxy could not read its session state. Nothing changed.]"
	}
	st.number(p.msgs, false)
	c := newConv(p.msgs, st)
	if name == decompressTool {
		res, changed := c.decompress(fmt.Sprint(args.BlockID), args.Restore == true || args.Restore == "true",
			func(id string) (json.RawMessage, error) { return os.ReadFile(s.originalPath(sid, id)) },
			func(id, text string) string {
				// 원문을 읽을 수 있는 글로 보관본 옆에 둔다: 모델이 자기 파일 도구로 필요한 곳만 읽는다.
				path := filepath.Join(s.stateDir, sid+".d", id+".txt")
				if err := writeFileAtomic(path, []byte(text)); err != nil {
					s.logf("fold %s: %v", sid, err)
					return ""
				}
				return path
			})
		if changed {
			if err := st.save(path); err != nil {
				return "[decompress FAILED: the proxy could not save its state (" + err.Error() + "). Nothing changed.]"
			}
			s.logf("fold %s: %s", sid, strings.TrimSpace(marker(name, res)))
		}
		return res
	}
	var content string
	if json.Unmarshal(args.Content, &content) != nil {
		return "[Compression FAILED: compress takes ONE 'content' string — each block starts with its header line 'mNNNNN–mNNNNN optional topic' followed by that block's summary. Nothing was folded.]"
	}
	res, originals := c.compress(content, time.Now())
	if originals == nil {
		return res
	}
	// 원본을 먼저 남기고 그다음에 상태를 쓴다: 상태에 있는 블록은 언제나 보관본이 있다.
	for id, raw := range originals {
		if err := writeFileAtomic(s.originalPath(sid, id), raw); err != nil {
			return "[Compression FAILED: the proxy could not store the original messages (" + err.Error() + "). Nothing was folded.]"
		}
	}
	st.lane(p.lane).Shown = 0 // 접었으면 쪽지 기준을 지운다: 접을 것이 다시 쌓이면 바로 보인다
	if err := st.save(path); err != nil {
		return "[Compression FAILED: the proxy could not save its state (" + err.Error() + "). Nothing was folded.]"
	}
	s.logf("fold %s: %s", sid, strings.TrimSpace(marker(name, res)))
	return res
}
