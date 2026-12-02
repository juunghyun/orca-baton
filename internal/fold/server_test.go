package fold

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type seen struct {
	Method, URI string
	Header      http.Header
	Body        string
}

// fakeUpstream 은 가짜 Anthropic. 받은 요청을 기록하고 reply 로 답한다. 진짜 API 는 부르지 않는다.
type fakeUpstream struct {
	*httptest.Server
	mu    sync.Mutex
	reqs  []seen
	reply func(n int, w http.ResponseWriter, r *http.Request)
}

func (u *fakeUpstream) seen() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seen(nil), u.reqs...)
}

// newProxy 는 가짜 상류와 그 앞의 프록시를 띄운다. 상태 폴더는 시험용 임시 폴더.
func newProxy(t *testing.T, reply func(n int, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *fakeUpstream) {
	t.Helper()
	return newProxyIn(t, t.TempDir(), reply)
}

// newProxyIn 은 상태 폴더를 정해서 띄운다. 같은 폴더로 다시 띄우면 프록시를 재시작한 것과 같다.
func newProxyIn(t *testing.T, stateDir string, reply func(n int, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *fakeUpstream) {
	t.Helper()
	up := &fakeUpstream{reply: reply}
	up.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		n := len(up.reqs)
		up.reqs = append(up.reqs, seen{r.Method, r.URL.RequestURI(), r.Header.Clone(), string(b)})
		up.mu.Unlock()
		up.reply(n, w, r)
	}))
	t.Cleanup(up.Close)
	s, err := New(up.URL, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	s.logf = t.Logf
	px := httptest.NewServer(s)
	t.Cleanup(px.Close)
	return px, up
}

func do(t *testing.T, method, url, body string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(b)
}

func TestPassThroughKeepsBytesAndHeaders(t *testing.T) {
	px, up := newProxy(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Request-Id", "req_1")
		io.WriteString(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n")
	})
	// 세션 헤더가 없으면 본문을 한 바이트도 바꾸지 않는다(키 순서·공백 포함).
	body := `{"model":"m", "stream":true,"messages":[{"role":"user","content":"hi <b>&"}],"z":1.0}`
	res, got := do(t, "POST", px.URL+"/v1/messages?beta=true", body,
		"Authorization", "Bearer secret-token", "X-Api-Key", "k", "Anthropic-Version", "2023-06-01", "Content-Type", "application/json")
	if res.StatusCode != 200 || got != "event: ping\ndata: {\"type\": \"ping\"}\n\n" || res.Header.Get("Request-Id") != "req_1" ||
		res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("response changed: %d %q %v", res.StatusCode, got, res.Header)
	}
	r := up.seen()[0]
	if r.Method != "POST" || r.URI != "/v1/messages?beta=true" || r.Body != body {
		t.Fatalf("request changed: %+v", r)
	}
	if r.Header.Get("Authorization") != "Bearer secret-token" || r.Header.Get("X-Api-Key") != "k" ||
		r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("X-Forwarded-For") != "" {
		t.Fatalf("auth headers must pass untouched, nothing added: %v", r.Header)
	}

	// 다른 경로와 오류 응답도 그대로.
	res, got = do(t, "GET", px.URL+"/v1/models", "")
	if res.StatusCode != 401 || !strings.Contains(got, "authentication_error") || up.seen()[1].URI != "/v1/models" {
		t.Fatalf("other paths: %d %q", res.StatusCode, got)
	}

	res, got = do(t, "GET", px.URL+HealthPath, "")
	if res.StatusCode != 200 || !strings.Contains(got, `"ok":true`) || len(up.seen()) != 2 {
		t.Fatalf("health is answered locally: %d %q", res.StatusCode, got)
	}

	// 루프백이 아닌 Host 로는 답하지 않는다.
	req, _ := http.NewRequest("GET", px.URL+HealthPath, nil)
	req.Host = "evil.example"
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 403 {
		t.Fatalf("foreign Host must be refused: %v %v", res, err)
	}
}

func TestPassThroughStreamsWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	px, _ := newProxy(t, func(n int, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: a\ndata: 1\n\n")
		w.(http.Flusher).Flush()
		<-release // 클라이언트가 첫 이벤트를 받을 때까지 상류는 끝나지 않는다
		io.WriteString(w, "event: b\ndata: 2\n\n")
	})
	res, err := http.Post(px.URL+"/v1/messages", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make(chan string, 1)
	rd := bufio.NewReader(res.Body)
	go func() {
		l, _ := rd.ReadString('\n')
		first <- l
	}()
	select {
	case l := <-first:
		if l != "event: a\n" {
			t.Fatalf("first line %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first event was held back until the upstream finished")
	}
	close(release)
	rest, _ := io.ReadAll(rd)
	if string(rest) != "data: 1\n\nevent: b\ndata: 2\n\n" {
		t.Fatalf("rest %q", rest)
	}
}
