package fold

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testSID = "sess-1"

const testTools = `[{"name":"Bash","description":"run","input_schema":{"type":"object"}}]`

// convo 는 도구가 있는 스트리밍 요청 본문. msgs 는 메시지 객체의 원문 JSON.
func convo(msgs ...string) string {
	return `{"model":"claude-x","max_tokens":100,"stream":true,"tools":` + testTools + `,"messages":[` + strings.Join(msgs, ",") + `]}`
}

func sseOK(n int, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n")
}

// send 는 세션 헤더를 붙여 /v1/messages 로 보낸다.
func send(t *testing.T, px *httptest.Server, body string) (*http.Response, string) {
	t.Helper()
	return do(t, "POST", px.URL+"/v1/messages?beta=true", body, "X-Claude-Code-Session-Id", testSID, "Content-Type", "application/json")
}

// sentMessages 는 상류가 받은 본문의 메시지들(원문 JSON).
func sentMessages(t *testing.T, body string) []string {
	t.Helper()
	var b struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatalf("upstream body is not JSON: %v\n%s", err, body)
	}
	out := make([]string, len(b.Messages))
	for i, m := range b.Messages {
		out[i] = string(m)
	}
	return out
}

func tag(tokens string, n int) string {
	return `{"type":"text","text":"<fold-ref tokens=\"` + tokens + `\">` + refName(n) + `</fold-ref>"}`
}

func TestNumbersSurviveTurnsAndRestarts(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, sseOK)
	// assistant 메시지는 이상한 공백·이스케이프까지 바이트 그대로 나가야 한다(thinking 서명).
	a1 := `{"role":"assistant","content":[{"type":"thinking","thinking":"a  <b>", "signature":"c2ln=="},{"type":"tool_use","id":"t1","name":"Bash","input":{"b":1,"a":1.0}}]}`
	send(t, px, convo(
		`{"role":"user","content":"first"}`,
		a1,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"out","cache_control":{"type":"ephemeral"}}]}`,
	))
	want := []string{
		`{"role":"user","content":[{"type":"text","text":"first"},` + tag("2", 1) + `]}`,
		a1,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"out","cache_control":{"type":"ephemeral"}},` + tag("1", 3) + `]}`,
	}
	if got := sentMessages(t, up.seen()[0].Body); !slices.Equal(got, want) {
		t.Fatalf("turn 1\n got %q\nwant %q", got, want)
	}
	if !strings.HasPrefix(up.seen()[0].Body, `{"model":"claude-x","max_tokens":100,"stream":true,"tools":`+testTools[:len(testTools)-1]+`,{"name":"compress",`) {
		t.Fatalf("top-level keys and tools must keep their bytes and order:\n%s", up.seen()[0].Body)
	}

	// 다음 턴: cache_control 이 옮겨 가고, 첫 메시지는 문자열에서 블록 배열로 바뀌고, 같은 글이 두 번씩 나온다.
	turn2 := convo(
		`{"role":"user","content":[{"type":"text","text":"first","cache_control":{"type":"ephemeral"}}]}`,
		a1,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"out"}]}`,
		`{"role":"assistant","content":[{"type":"text","text":"done"}]}`,
		`{"role":"user","content":"continue"}`,
		`{"role":"assistant","content":[{"type":"text","text":"done"}]}`,
		`{"role":"user","content":"continue"}`,
	)
	send(t, px, turn2)
	got := sentMessages(t, up.seen()[1].Body)
	for i, n := range map[int]int{0: 1, 2: 3, 4: 5, 6: 7} {
		if !strings.Contains(got[i], refName(n)+"</fold-ref>") {
			t.Errorf("message %d should keep/get %s: %s", i, refName(n), got[i])
		}
	}
	if got[1] != a1 || got[3] != got[5] || strings.Contains(got[3], "fold-ref") {
		t.Fatalf("assistant messages must not change: %q", got)
	}

	// 프록시를 다시 띄워도(상태 파일에서 복원) 같은 대화는 같은 바이트가 된다.
	px2, up2 := newProxyIn(t, dir, sseOK)
	send(t, px2, turn2)
	if up2.seen()[0].Body != up.seen()[1].Body {
		t.Fatalf("after a restart the same history must produce the same bytes\n%s\n%s", up2.seen()[0].Body, up.seen()[1].Body)
	}

	// 예전 메시지가 사라져도(클라이언트 자체 압축) 그 번호는 다시 쓰지 않는다.
	send(t, px2, convo(`{"role":"user","content":"a summary the client made"}`))
	if got := sentMessages(t, up2.seen()[1].Body); !strings.Contains(got[0], "m00008</fold-ref>") {
		t.Fatalf("new message must take a fresh number: %q", got)
	}
	path := filepath.Join(dir, testSID+".json")
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}
	st, err := loadState(path)
	if err != nil || st.Next != 9 || len(st.Refs) != 8 {
		t.Fatalf("state: %+v %v", st, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*tmp")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestRequestsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	px, up := newProxyIn(t, dir, sseOK)
	url := px.URL + "/v1/messages"
	body := convo(`{"role":"user","content":"hi"}`)
	toolless := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`
	threaded := `{"thread":{"type":"continue"},"tools":` + testTools + `,"messages":[{"role":"user","content":"hi"}]}`
	clash := `{"tools":[{"name":"compress"}],"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name, body string
		header     []string
	}{
		{"no session header", body, nil},
		{"unsafe session id", body, []string{"X-Claude-Code-Session-Id", "../../etc/x"}},
		{"compressed body", body, []string{"X-Claude-Code-Session-Id", testSID, "Content-Encoding", "gzip"}},
		{"no tools", toolless, []string{"X-Claude-Code-Session-Id", testSID}},
		{"server-side thread", threaded, []string{"X-Claude-Code-Session-Id", testSID}},
		{"client already has a compress tool", clash, []string{"X-Claude-Code-Session-Id", testSID}},
		{"not JSON", `{"messages":[`, []string{"X-Claude-Code-Session-Id", testSID}},
		{"messages is not an array", `{"tools":` + testTools + `,"messages":"x"}`, []string{"X-Claude-Code-Session-Id", testSID}},
	}
	for i, c := range cases {
		do(t, "POST", url, c.body, c.header...)
		if got := up.seen()[i].Body; got != c.body {
			t.Errorf("%s: body changed\n got %s\nwant %s", c.name, got, c.body)
		}
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("no state may be written for requests left alone: %v", files)
	}

	// 깨진 상태 파일은 덮어쓰지 않고, 그 세션의 요청은 그대로 통과시킨다.
	path := filepath.Join(dir, testSID+".json")
	os.WriteFile(path, []byte("{broken"), 0o600)
	send(t, px, body)
	if b, _ := os.ReadFile(path); up.seen()[len(cases)].Body != body || string(b) != "{broken" {
		t.Fatalf("broken state: body=%s file=%s", up.seen()[len(cases)].Body, b)
	}
}

// 번호표의 크기는 cache_control 이 옮겨 다녀도 같아야 한다: 달라지면 그 메시지부터 캐시 접두사가 깨진다.
func TestTagIgnoresCacheControl(t *testing.T) {
	plain := `{"role":"user","content":[{"type":"search_result","source":"s","title":"t","content":[{"type":"text","text":"` + strings.Repeat("a", 3990) + `"}]}]}`
	marked := strings.Replace(plain, `"title":"t"`, `"title":"t","cache_control":{"type":"ephemeral","ttl":"1h"}`, 1)
	a, err := parseMessages(json.RawMessage("[" + plain + "]"))
	b, err2 := parseMessages(json.RawMessage("[" + marked + "]"))
	if err != nil || err2 != nil || a[0].hash != b[0].hash || a[0].tokens != b[0].tokens || a[0].chars != b[0].chars {
		t.Fatalf("cache_control changed the size: %d/%d tokens, %d/%d chars", a[0].tokens, b[0].tokens, a[0].chars, b[0].chars)
	}
}
