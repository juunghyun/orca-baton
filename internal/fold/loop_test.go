package fold

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sse(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func msgStart(id string, input int) string {
	return sse("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":%q,"type":"message","role":"assistant","model":"claude-x","content":[],"stop_reason":null,"usage":{"input_tokens":%d,"cache_read_input_tokens":40,"output_tokens":1}}}`, id, input))
}

func textBlk(i int, text string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i)) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, i, text)) +
		sse("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
}

func thinkBlk(i int, thinking, sig string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":"","signature":""}}`, i)) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%q}}`, i, thinking)) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":%q}}`, i, sig)) +
		sse("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
}

// toolBlk 는 도구 호출 블록. 입력 JSON 은 진짜 API 처럼 두 조각으로 나눠 보낸다.
func toolBlk(i int, id, name, input string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, i, id, name)) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, i, quote(input[:5]))) +
		sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, i, quote(input[5:]))) +
		sse("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
}

func msgEnd(stop string, output int) string {
	return sse("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":%d}}`, stop, output)) +
		sse("message_stop", `{"type":"message_stop"}`)
}

func compressInput(content string) string { return `{"content":` + string(quote(content)) + `}` }

// script 는 요청 순서대로 준비한 SSE 를 돌려주는 가짜 상류. 준비한 것이 떨어지면 마지막 것을 되풀이한다.
func script(replies ...string) func(n int, w http.ResponseWriter, r *http.Request) {
	return func(n int, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		io.WriteString(w, replies[min(n, len(replies)-1)])
	}
}

type gotBlock struct{ typ, name, text string }

// readTurn 은 클라이언트가 받은 스트림이 Anthropic SSE 로서 온전한지 확인하고 블록들을 돌려준다:
// message_start 한 번, 블록 index 는 0 부터 빈틈없이, 블록마다 start→delta→stop, message_delta 한 번, message_stop 으로 끝.
func readTurn(t *testing.T, stream string) (blocks []gotBlock, delta map[string]any) {
	t.Helper()
	open, phase := -1, 0 // 0 시작 전, 1 블록들, 2 message_delta 뒤, 3 끝
	for _, chunk := range strings.Split(strings.TrimSuffix(stream, "\n\n"), "\n\n") {
		name, data, ok := strings.Cut(chunk, "\ndata: ")
		var d struct {
			Type         string
			Index        int
			ContentBlock struct{ Type, Name string } `json:"content_block"`
			Delta        map[string]any
			Usage        map[string]any
		}
		if !ok || json.Unmarshal([]byte(data), &d) != nil || name != "event: "+d.Type {
			t.Fatalf("bad SSE event %q", chunk)
		}
		switch d.Type {
		case "ping":
		case "message_start":
			if phase != 0 {
				t.Fatalf("second message_start in\n%s", stream)
			}
			phase = 1
		case "content_block_start":
			if phase != 1 || open >= 0 || d.Index != len(blocks) {
				t.Fatalf("block start out of order (index %d, want %d, open %d) in\n%s", d.Index, len(blocks), open, stream)
			}
			open = d.Index
			blocks = append(blocks, gotBlock{typ: d.ContentBlock.Type, name: d.ContentBlock.Name})
		case "content_block_delta":
			if d.Index != open {
				t.Fatalf("delta for block %d while block %d is open in\n%s", d.Index, open, stream)
			}
			for _, k := range []string{"text", "thinking", "partial_json", "signature"} {
				if s, ok := d.Delta[k].(string); ok {
					blocks[open].text += s
				}
			}
		case "content_block_stop":
			if d.Index != open {
				t.Fatalf("stop for block %d while block %d is open in\n%s", d.Index, open, stream)
			}
			open = -1
		case "message_delta":
			if phase != 1 || open >= 0 {
				t.Fatalf("message_delta out of order in\n%s", stream)
			}
			phase, delta = 2, map[string]any{"stop_reason": d.Delta["stop_reason"], "usage": d.Usage}
		case "message_stop":
			if phase != 2 {
				t.Fatalf("message_stop out of order in\n%s", stream)
			}
			phase = 3
		default:
			t.Fatalf("unexpected event %q in\n%s", d.Type, stream)
		}
	}
	if phase != 3 {
		t.Fatalf("stream did not end with message_stop:\n%s", stream)
	}
	return blocks, delta
}

func TestLoopRunsCompressAndAsksAgain(t *testing.T) {
	dir := t.TempDir()
	call := compressInput("m00003–m00006 exploring\n" + okSummary)
	px, up := newProxyIn(t, dir, script(
		msgStart("msg_1", 900)+sse("ping", `{"type":"ping"}`)+thinkBlk(0, "need  room", "sig==")+textBlk(1, "Folding.")+toolBlk(2, "toolu_c1", "compress", call)+msgEnd("tool_use", 30),
		msgStart("msg_2", 500)+textBlk(0, "Continuing.")+toolBlk(1, "toolu_b1", "Bash", `{"command":"ls"}`)+msgEnd("tool_use", 20),
		msgStart("msg_3", 510)+textBlk(0, "ok")+msgEnd("end_turn", 2),
	))
	res, stream := do(t, "POST", px.URL+"/v1/messages?beta=true", convo(story()...),
		"X-Claude-Code-Session-Id", testSID, "Authorization", "Bearer secret-token", "Accept-Encoding", "br, zstd")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") || res.Header.Get("Anthropic-Ratelimit-Unified-Status") != "allowed" {
		t.Fatalf("response head: %d %v", res.StatusCode, res.Header)
	}

	// 클라이언트가 받는 것: 상류 응답 둘이 메시지 하나로. compress 호출 대신 영수증 한 줄, 진짜 도구 호출은 그대로.
	blocks, delta := readTurn(t, stream)
	want := []gotBlock{
		{"thinking", "", "need  roomsig=="},
		{"text", "", "Folding."},
		{"text", "", "\n📦 [fold] Compressed m00002–m00006 → 1 block(s), ~1.5K tokens saved.\n"},
		{"text", "", "Continuing."},
		{"tool_use", "Bash", `{"command":"ls"}`},
	}
	if fmt.Sprint(blocks) != fmt.Sprint(want) {
		t.Fatalf("client blocks\n got %q\nwant %q", blocks, want)
	}
	if strings.Contains(stream, "toolu_c1") || strings.Contains(stream, "msg_2") || !strings.Contains(stream, `"id":"msg_1"`) {
		t.Fatalf("the compress call and the second message_start must not reach the client:\n%s", stream)
	}
	// 끝은 마지막 응답의 것: stop_reason, 그리고 그 응답의 입력 usage.
	if got, _ := json.Marshal(delta); string(got) != `{"stop_reason":"tool_use","usage":{"cache_read_input_tokens":40,"input_tokens":500,"output_tokens":20}}` {
		t.Fatalf("closing message_delta: %s", got)
	}

	reqs := up.seen()
	if len(reqs) != 2 {
		t.Fatalf("want 2 upstream requests, got %d", len(reqs))
	}
	for i, r := range reqs {
		if r.URI != "/v1/messages?beta=true" || r.Header.Get("Authorization") != "Bearer secret-token" || strings.Contains(r.Header.Get("Accept-Encoding"), "br") ||
			r.Header.Get("X-Claude-Code-Session-Id") != testSID || !strings.Contains(r.Body, `{"name":"compress","description":`) || !strings.Contains(r.Body, `,"system":"CONTEXT FOLDING\n`) {
			t.Fatalf("upstream request %d: %s %v\n%.300s", i, r.URI, r.Header, r.Body)
		}
	}
	// 재요청: 방금 접은 모습의 대화 + 받은 그대로의 assistant 메시지(thinking 과 서명 포함) + 도구 결과.
	got := sentMessages(t, reqs[1].Body)
	if len(got) != 11 || !strings.Contains(got[1], "section b1: m00002–m00006] — exploring") {
		t.Fatalf("follow-up history: %d messages\n%.300s", len(got), got[1])
	}
	wantAsst := `{"role":"assistant","content":[{"type":"thinking","thinking":"need  room","signature":"sig=="},{"type":"text","text":"Folding."},{"type":"tool_use","id":"toolu_c1","name":"compress","input":` + call + `}]}`
	if got[9] != wantAsst {
		t.Fatalf("replayed assistant message\n got %s\nwant %s", got[9], wantAsst)
	}
	if !strings.HasPrefix(got[10], `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_c1","content":"[Compressed m00002–m00006 → 1 block(s), ~1.5K tokens saved.]\n · b1 m00002–m00006 (5 msgs)`) {
		t.Fatalf("tool result: %s", got[10])
	}
	// 접은 지점 앞은 첫 요청과 같은 바이트다.
	if first := reqs[0].Body; reqs[1].Body[:strings.Index(reqs[1].Body, `{"role":"user","content":[{"type":"text","text":"[Compressed`)] != first[:strings.Index(first, asstUse("t1"))] {
		t.Fatal("bytes before the fold point changed between the two requests")
	}

	// 원본은 보관 파일에, 블록은 상태 파일에.
	orig, err := os.ReadFile(filepath.Join(dir, testSID+".d", "b1.json"))
	if err != nil || string(orig) != "["+strings.Join(story()[1:6], ",")+"]" {
		t.Fatalf("stored originals: %v\n%.200s", err, orig)
	}
	if st, err := loadState(filepath.Join(dir, testSID+".json")); err != nil || len(st.Blocks) != 1 || !st.Blocks[0].Active {
		t.Fatalf("state: %+v %v", st, err)
	}

	// 다음 턴: 클라이언트 기록에는 compress 호출이 없다(영수증 글만 있다). 접힌 모습은 이어진다.
	next := append(story(),
		`{"role":"assistant","content":[{"type":"thinking","thinking":"need  room","signature":"sig=="},{"type":"text","text":"Folding."},{"type":"text","text":"\n📦 [fold] Compressed m00002–m00006 → 1 block(s), ~1.5K tokens saved.\n"},{"type":"text","text":"Continuing."},{"type":"tool_use","id":"toolu_b1","name":"Bash","input":{"command":"ls"}}]}`,
		toolRes("toolu_b1", 10))
	_, stream = send(t, px, convo(next...))
	if blocks, _ := readTurn(t, stream); len(blocks) != 1 || blocks[0].text != "ok" {
		t.Fatalf("plain turn must pass as is: %q", blocks)
	}
	got = sentMessages(t, up.seen()[2].Body)
	if len(got) != 11 || !strings.Contains(got[1], "section b1") || strings.Contains(up.seen()[2].Body, "toolu_c1") || got[9] != next[13] {
		t.Fatalf("next turn: %d messages\n%s", len(got), got[9])
	}
}

func TestLoopStopsAfterTenResponses(t *testing.T) {
	// 모델이 실패하는 compress 를 끝없이 부른다.
	px, up := newProxy(t, script(msgStart("msg_x", 100)+textBlk(0, "again")+toolBlk(1, "toolu_x", "compress", compressInput("m00002–m00006 x\nshort"))+msgEnd("tool_use", 5)))
	_, stream := send(t, px, convo(story()...))
	blocks, delta := readTurn(t, stream)
	if len(up.seen()) != maxRounds || len(blocks) != 2*maxRounds {
		t.Fatalf("want %d upstream requests, got %d (%d client blocks)", maxRounds, len(up.seen()), len(blocks))
	}
	// 모델이 보낸 내용이 검증에 걸린 것은 ⚠️, 프록시 자체의 오류만 ❌.
	if blocks[1].text != "\n⚠️ [fold] Compression FAILED: summary for m00002–m00006 is too short (5 chars, min 50). The summary must capture the range's key information. Nothing was folded.\n" {
		t.Fatalf("failure receipt: %q", blocks[1].text)
	}
	if got := marker(compressTool, "[Compression FAILED: the proxy could not save its state (disk full). Nothing was folded.]"); !strings.HasPrefix(got, "\n❌ [fold] ") {
		t.Fatalf("proxy error receipt: %q", got)
	}
	if delta["stop_reason"] != "end_turn" {
		t.Fatalf("the turn must end cleanly at the limit: %v", delta)
	}
	// 고리 안의 기록은 쌓인다: 열 번째 요청에는 앞선 아홉 번의 호출과 결과가 있다.
	if got := sentMessages(t, up.seen()[maxRounds-1].Body); len(got) != 13+2*(maxRounds-1) {
		t.Fatalf("last request carries %d messages", len(got))
	}
}

func TestLoopEdges(t *testing.T) {
	dir := t.TempDir()
	call := compressInput("m00002–m00006 exploring\n" + okSummary)
	jsonErr := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
	}
	var replies []any
	px, up := newProxyIn(t, dir, func(n int, w http.ResponseWriter, r *http.Request) {
		switch v := replies[n].(type) {
		case string:
			script(v)(0, w, r)
		case func(http.ResponseWriter):
			v(w)
		}
	})
	replies = []any{
		// 1) 프록시 도구와 진짜 도구가 같이 온 응답: 다시 묻지 않는다. 접기는 실행되고 진짜 호출은 클라이언트로 간다.
		msgStart("msg_1", 900) + toolBlk(0, "toolu_c1", "compress", call) + toolBlk(1, "toolu_b1", "Bash", `{"command":"ls"}`) + msgEnd("tool_use", 9),
		// 2) 첫 응답이 오류면 그대로 돌려준다.
		jsonErr(401, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`),
		// 3) decompress(restore), 그리고 재요청이 오류로 끝난다.
		msgStart("msg_3", 900) + toolBlk(0, "toolu_d1", "decompress", `{"blockId":"b1","restore":true}`) + msgEnd("tool_use", 9),
		jsonErr(529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
		// 4) 다시 보낼 수 없는 블록(모르는 종류)이 섞인 응답: 다시 묻지 않고 턴을 닫는다.
		msgStart("msg_5", 900) + sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"mystery","data":"?"}}`) +
			sse("content_block_stop", `{"type":"content_block_stop","index":0}`) + toolBlk(1, "toolu_c2", "compress", call) + msgEnd("tool_use", 9),
	}

	_, stream := send(t, px, convo(story()...))
	blocks, delta := readTurn(t, stream)
	if len(up.seen()) != 1 || len(blocks) != 2 || !strings.HasPrefix(blocks[0].text, "\n📦 [fold] Compressed m00002–m00006") || blocks[1] != (gotBlock{"tool_use", "Bash", `{"command":"ls"}`}) || delta["stop_reason"] != "tool_use" {
		t.Fatalf("mixed response: %d requests, %q %v", len(up.seen()), blocks, delta)
	}
	if !strings.Contains(stream, `"id":"toolu_b1"`) || strings.Contains(stream, "toolu_c1") {
		t.Fatalf("the client tool call must keep its id:\n%s", stream)
	}

	res, body := send(t, px, convo(story()...))
	if res.StatusCode != 401 || res.Header.Get("Content-Type") != "application/json" || !strings.Contains(body, "authentication_error") {
		t.Fatalf("first-response error must pass through: %d %s", res.StatusCode, body)
	}

	_, stream = send(t, px, convo(story()...))
	if !strings.Contains(stream, "📤 [fold] Block b1 restored: m00002–m00006 (5 messages") ||
		!strings.HasSuffix(stream, sse("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)) {
		t.Fatalf("failed follow-up must end with an SSE error:\n%s", stream)
	}
	if got := sentMessages(t, up.seen()[3].Body); len(got) != 15 || strings.Contains(got[1], "[Compressed") {
		t.Fatalf("after a restore the follow-up carries the original messages again: %d", len(got))
	}

	_, stream = send(t, px, convo(story()...))
	blocks, delta = readTurn(t, stream)
	if len(up.seen()) != 5 || len(blocks) != 2 || blocks[0].typ != "mystery" || delta["stop_reason"] != "end_turn" {
		t.Fatalf("unreplayable response: %d requests, %q %v", len(up.seen()), blocks, delta)
	}
}

// decompress 는 원문을 도구 결과와 파일로 돌려줄 뿐, 대화는 접힌 채다: 앞쪽 바이트가 바뀌지 않는다.
func TestLoopDecompressReadsWithoutUnfolding(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, script(
		msgStart("msg_1", 900)+toolBlk(0, "toolu_c1", "compress", compressInput("m00002–m00006 exploring\n"+okSummary))+msgEnd("tool_use", 9),
		msgStart("msg_2", 500)+toolBlk(0, "toolu_d1", "decompress", `{"blockId":"b1"}`)+msgEnd("tool_use", 9),
		msgStart("msg_3", 510)+textBlk(0, "ok")+msgEnd("end_turn", 2),
	))
	_, stream := send(t, px, convo(story()...))
	path := filepath.Join(dir, testSID+".d", "b1.txt")
	head := "Block b1 content — 5 message(s), ~1.6K tokens, saved to " + path
	if blocks, _ := readTurn(t, stream); len(blocks) != 3 || blocks[1].text != "\n📤 [fold] "+head+"\n" || blocks[2].text != "ok" {
		t.Fatalf("client blocks: %q", blocks)
	}
	reqs := up.seen()
	if len(reqs) != 3 {
		t.Fatalf("want 3 upstream requests, got %d", len(reqs))
	}
	before, got := sentMessages(t, reqs[1].Body), sentMessages(t, reqs[2].Body)
	if len(got) != 13 || !strings.Contains(got[1], "section b1: m00002–m00006]") || strings.Join(got[:11], ",") != strings.Join(before, ",") {
		t.Fatalf("the follow-up after a read must keep the folded history byte for byte: %d messages", len(got))
	}
	if !strings.HasPrefix(got[12], `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_d1","content":"[`+head+`]\n── m00002 [assistant]\ntool_use Bash: `) ||
		!strings.Contains(got[12], "The block stays folded.") {
		t.Fatalf("tool result: %.400s", got[12])
	}
	text, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(text), "── m00002 [assistant]\n") || !strings.HasSuffix(string(text), "── m00006 [assistant]\nfound it\n") {
		t.Fatalf("saved text: %v\n%.200s", err, text)
	}
	if st, err := loadState(filepath.Join(dir, testSID+".json")); err != nil || len(st.Blocks) != 1 || !st.Blocks[0].Active {
		t.Fatalf("state: %+v %v", st, err)
	}
}

// 재요청 응답이 이벤트 중간에 끊겨도 클라이언트가 받는 것은 온전한 이벤트들이고, 끝은 error 이벤트다.
func TestLoopFollowUpCutMidEvent(t *testing.T) {
	call := compressInput("m00002–m00006 exploring\n" + okSummary)
	events := func(stream string) []string {
		t.Helper()
		if !strings.HasSuffix(stream, "\n\n") {
			t.Fatalf("stream must end on an event boundary:\n%q", stream[max(0, len(stream)-200):])
		}
		var names []string
		for _, chunk := range strings.Split(strings.TrimSuffix(stream, "\n\n"), "\n\n") {
			name, data, ok := strings.Cut(chunk, "\ndata: ")
			if !ok || !json.Valid([]byte(data)) {
				t.Fatalf("broken SSE event %q", chunk)
			}
			names = append(names, strings.TrimPrefix(name, "event: "))
		}
		return names
	}
	// 1) 블록 내용 중간에서 끊긴다.
	px, _ := newProxy(t, script(
		msgStart("msg_1", 900)+toolBlk(0, "toolu_c1", "compress", call)+msgEnd("tool_use", 9),
		msgStart("msg_2", 500)+sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_d",
	))
	_, stream := send(t, px, convo(story()...))
	if names := events(stream); names[len(names)-1] != "error" || strings.Count(stream, "content_block_delta") != 2 {
		t.Fatalf("a cut follow-up must end with a clean error event: %v", names)
	}
	// 2) message_delta 까지 오고 message_stop 앞에서 끊긴다: 턴은 정상으로 닫는다.
	px, _ = newProxy(t, script(
		msgStart("msg_1", 900)+toolBlk(0, "toolu_c1", "compress", call)+msgEnd("tool_use", 9),
		msgStart("msg_2", 500)+textBlk(0, "done")+sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`),
	))
	_, stream = send(t, px, convo(story()...))
	if blocks, delta := readTurn(t, stream); len(blocks) != 2 || delta["stop_reason"] != "end_turn" {
		t.Fatalf("turn cut before message_stop: %q %v", blocks, delta)
	}
}
