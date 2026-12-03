package baton

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// foldSandbox 는 시험용 포트와 baton-fold 바이너리를 정한다. 실사용 포트(48170)와 상태 폴더에는 닿지 않는다.
// 시험이 띄운 프록시는 끝날 때 죽인다.
func foldSandbox(t *testing.T) (env []string, url string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	url = "http://127.0.0.1:" + port
	t.Cleanup(func() {
		if pid := foldPID(url); pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return []string{"BATON_FOLD_BIN=" + foldBinary, "BATON_FOLD_PORT=" + port}, url
}

func foldOn(c *Config) { c.Accounts[0].Fold, c.Accounts[1].Fold = true, true }

func TestFoldIsOffUnlessTheAccountAsks(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(nil)
	env, url := foldSandbox(t)
	rc, log := s.run(s.mkdir("work"), env, "claude")
	if rc != 0 || !strings.Contains(log, "base=\n") || foldPID(url) != 0 || fileExists(s.path(".local/state/orca-baton/fold")) {
		t.Fatalf("without the fold setting nothing may change: rc=%d log=\n%s", rc, log)
	}
	if strings.Contains(s.read(".config/orca-baton/config.json"), "fold") {
		t.Fatal("config written without fold must not gain the key")
	}

	c, _ := loadConfig()
	if rc := c.cmdSet([]string{"fold", "personal", "on"}); rc != 0 || !strings.Contains(s.read(".config/orca-baton/config.json"), `"fold": true`) {
		t.Fatalf("set fold on: rc=%d\n%s", rc, s.read(".config/orca-baton/config.json"))
	}
	if rc := c.cmdSet([]string{"fold", "nobody", "on"}); rc != 1 {
		t.Fatalf("unknown account: rc=%d", rc)
	}
	// observe: 프록시는 거치되 요청은 고치지 않는 모드. off 는 둘 다 지운다.
	if rc := c.cmdSet([]string{"fold", "personal", "observe"}); rc != 0 || !strings.Contains(s.read(".config/orca-baton/config.json"), `"fold": true`) ||
		!strings.Contains(s.read(".config/orca-baton/config.json"), `"foldObserve": true`) {
		t.Fatalf("set fold observe: rc=%d\n%s", rc, s.read(".config/orca-baton/config.json"))
	}
	if rc := c.cmdSet([]string{"fold", "personal", "on"}); rc != 0 || strings.Contains(s.read(".config/orca-baton/config.json"), "foldObserve") {
		t.Fatalf("set fold on must leave observe mode: rc=%d", rc)
	}
	c.cmdSet([]string{"fold", "personal", "observe"})
	if rc := c.cmdSet([]string{"fold", "personal", "off"}); rc != 0 || strings.Contains(s.read(".config/orca-baton/config.json"), "fold") {
		t.Fatalf("set fold off: rc=%d", rc)
	}
}

// 관찰 모드로 띄운 claude 는 프록시의 관찰 주소를 받는다. 접기를 켠 실행은 요청 종류 헤더를 켜는 값도 받는다.
func TestFoldObserveUsesItsOwnAddress(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(func(c *Config) {
		foldOn(c)
		c.Accounts[0].FoldObserve, c.Accounts[1].FoldObserve = true, true
	})
	env, url := foldSandbox(t)
	rc, log := s.run(s.mkdir("work"), env, "claude")
	if rc != 0 || !strings.Contains(log, "base="+url+"/__fold/observe\n") || !strings.Contains(log, "hint=1\n") || foldPID(url) == 0 {
		t.Fatalf("rc=%d out=%s log=\n%s", rc, s.out, log)
	}
	// 그 안에서 다시 띄운 claude 는 받은 주소를 그대로 쓴다(경고 없이).
	rc, log = s.run(s.path("work"), append(env, "ANTHROPIC_BASE_URL="+url+"/__fold/observe"), "claude")
	if rc != 0 || !strings.Contains(log, "base="+url+"/__fold/observe\n") || strings.Contains(s.out, "already set") {
		t.Fatalf("nested run: rc=%d out=%s log=\n%s", rc, s.out, log)
	}
}

func TestFoldFailsOpen(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(foldOn)
	env, url := foldSandbox(t)
	// 프록시를 띄울 수 없다: 경고만 하고 claude 는 접기 없이 뜬다.
	env[0] = "BATON_FOLD_BIN=" + s.path("no-such-baton-fold")
	rc, log := s.run(s.mkdir("work"), env, "claude", "hello")
	if rc != 0 || len(runs(log)) != 1 || !strings.Contains(log, "base=\nhint=\n") || !strings.Contains(s.out, "context folding is off for this run") {
		t.Fatalf("rc=%d out=%s log=\n%s", rc, s.out, log)
	}
	// 이미 다른 주소를 쓰고 있으면 건드리지 않는다.
	rc, log = s.run(s.path("work"), append(env, "ANTHROPIC_BASE_URL=http://gateway.invalid"), "claude")
	if rc != 0 || !strings.Contains(log, "base=http://gateway.invalid\n") || !strings.Contains(s.out, "ANTHROPIC_BASE_URL is already set") {
		t.Fatalf("rc=%d out=%s log=\n%s", rc, s.out, log)
	}
	// 일회성 호출(-p)에는 붙이지 않는다.
	env[0] = "BATON_FOLD_BIN=" + foldBinary
	rc, log = s.run(s.path("work"), env, "claude", "-p", "quota?")
	if rc != 0 || !strings.Contains(log, "base=\n") || foldPID(url) != 0 {
		t.Fatalf("one-shot calls must not start the proxy: rc=%d log=\n%s", rc, log)
	}
}

func TestEnsureFoldStartsAndRestarts(t *testing.T) {
	s := newSandbox(t)
	env, url := foldSandbox(t)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	got, err := ensureFold()
	first := foldPID(url)
	if err != nil || got != url || first == 0 {
		t.Fatalf("start: %q %v pid=%d", got, err, first)
	}
	if again, _ := ensureFold(); again != url || foldPID(url) != first {
		t.Fatal("a healthy proxy must be reused")
	}
	// 프록시가 죽으면 다음 확인에서 다시 띄운다.
	syscall.Kill(first, syscall.SIGKILL)
	for i := 0; i < 100 && foldPID(url) != 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := ensureFold(); err != nil || foldPID(url) == 0 || foldPID(url) == first {
		t.Fatalf("restart: %v pid=%d (was %d)", err, foldPID(url), first)
	}
	if !fileExists(s.path(".local/state/orca-baton/fold/daemon.log")) {
		t.Fatal("the proxy log belongs under the state folder")
	}
}

func sse(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func TestFoldStateSurvivesSwap(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(foldOn)
	env, url := foldSandbox(t)

	// 가짜 Anthropic: 첫 응답에서 compress 를 부르고, 그 뒤로는 글로 답한다. 진짜 API 는 부르지 않는다.
	var mu sync.Mutex
	var bodies, auth []string
	summary := "Listed the work folder with ls; the config file is internal/fold/server.go; nothing failed."
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies, auth = append(bodies, string(b)), append(auth, r.Header.Get("Authorization")+" "+r.Header.Get("X-Claude-Code-Session-Id"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		out := sse("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":9000,"output_tokens":1}}}`)
		if n == 0 {
			out += sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_c1","name":"compress","input":{}}}`) +
				sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"content\":\"m00002–m00004 setup\\n`+summary+`\"}"}}`) +
				sse("content_block_stop", `{"type":"content_block_stop","index":0}`) +
				sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`)
		} else {
			out += sse("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
				sse("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`) +
				sse("content_block_stop", `{"type":"content_block_stop","index":0}`) +
				sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		}
		io.WriteString(w, out+sse("message_stop", `{"type":"message_stop"}`))
	}))
	defer up.Close()

	use := func(id string) string {
		return `{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"ls"}}]}`
	}
	result := func(id, fill string, n int) string {
		return `{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"` + strings.Repeat(fill, n) + `"}]}`
	}
	s.write("api.json", `{"model":"claude-x","max_tokens":100,"stream":true,"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}}],"messages":[`+
		strings.Join([]string{`{"role":"user","content":"task one"}`, use("t1"), result("t1", "x", 6000), `{"role":"assistant","content":[{"type":"text","text":"found it"}]}`,
			`{"role":"user","content":"second question"}`, use("t2"), result("t2", "y", 24000)}, ",")+`]}`)

	rc, log := s.run(s.mkdir("work"), append(env, "BATON_FOLD_UPSTREAM="+up.URL, "FAKE_API="+s.path("api.json"), "FAKE_AUTH=Bearer fake-token", "FAKE_SWAP=personal --yes", "FAKE_WAIT=1"), "claude")
	r := runs(log)
	if rc != 0 || len(r) != 2 || !strings.Contains(r[0], "acct=team") || !strings.Contains(r[1], "acct=personal") || !strings.Contains(r[1], "[--resume][sid-1]") {
		t.Fatalf("want a run on team and a resumed run on personal, rc=%d out=%s log=\n%s", rc, s.out, log)
	}
	if strings.Count(log, "base="+url+"\nhint=1\n") != 2 || strings.Count(log, "api=0\n") != 2 {
		t.Fatalf("both runs must talk through the proxy:\n%s\n%s", log, s.read("fake.log.api"))
	}
	// 클라이언트(가짜 claude)가 받은 것: compress 호출 대신 영수증 한 줄.
	if got := s.read("fake.log.api"); !strings.Contains(got, "📦 [fold] Compressed m00002–m00004") || strings.Contains(got, "toolu_c1") {
		t.Fatalf("client stream:\n%s", got)
	}

	mu.Lock()
	defer mu.Unlock()
	// 요청 셋: team 의 요청, 프록시의 재요청, 계정을 옮긴 뒤 같은 세션 ID 로 온 요청.
	if len(bodies) != 3 {
		t.Fatalf("want 3 upstream requests, got %d", len(bodies))
	}
	for i, a := range auth {
		if a != "Bearer fake-token sid-1" || !strings.Contains(bodies[i], `{"name":"compress",`) {
			t.Fatalf("request %d: auth/session %q", i, a)
		}
	}
	if !strings.Contains(bodies[0], strings.Repeat("x", 6000)) || strings.Contains(bodies[0], "section b1") {
		t.Fatal("the first request carries the full history")
	}
	// /swap 뒤: 같은 세션 ID 라 접은 상태가 계정을 넘어 이어진다.
	if !strings.Contains(bodies[2], "[Compressed conversation section b1: m00002–m00004] — setup") || strings.Contains(bodies[2], "xxxxxxxx") ||
		!strings.Contains(bodies[2], strings.Repeat("y", 24000)) {
		t.Fatalf("after the swap the same session must stay folded:\n%.600s", bodies[2])
	}
	state := s.read(".local/state/orca-baton/fold/sid-1.json")
	if !strings.Contains(state, `"id":"b1"`) || !fileExists(s.path(".local/state/orca-baton/fold/sid-1.d/b1.json")) {
		t.Fatalf("fold state must live under the state folder, keyed by session id:\n%.300s", state)
	}
	if fi, err := os.Stat(s.path(".local/state/orca-baton/fold/sid-1.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode: %v %v", fi, err)
	}
}

// 포트를 쥐고 답하지 않는 프로세스가 있어도 claude 실행을 오래 붙잡지 않는다.
func TestEnsureFoldGivesUpQuickly(t *testing.T) {
	newSandbox(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close() // 받기만 하고 답하지 않는다
		}
	}()
	t.Setenv("BATON_FOLD_BIN", foldBinary)
	t.Setenv("BATON_FOLD_PORT", fmt.Sprint(l.Addr().(*net.TCPAddr).Port))
	old := foldStartWait
	foldStartWait = 600 * time.Millisecond
	defer func() { foldStartWait = old }()
	start := time.Now()
	if url, err := ensureFold(); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("want a quick failure, got %q %v after %v", url, err, time.Since(start))
	}
}
