// Package fold 는 Claude Code 와 Anthropic API 사이에 서는 로컬 프록시다. 모델이 다 쓴 대화 구간을
// 직접 요약하면(compress), 다음 요청부터 그 구간을 요약 한 장으로 바꿔 보낸다. 설계는 docs/fold.md.
// baton 본체와 별도 프로세스다. 인증 헤더는 읽지도 저장하지도 않고 그대로 넘긴다.
package fold

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPort 는 baton 과 baton-fold 가 같이 쓰는 기본 포트. BATON_FOLD_PORT 로 바꾼다.
	DefaultPort = 48170
	// HealthPath 는 Anthropic API 경로와 겹치지 않는 상태 확인 경로.
	HealthPath = "/__fold/health"

	defaultUpstream = "https://api.anthropic.com"
	sessionHeader   = "X-Claude-Code-Session-Id"
)

// Version 은 릴리스 빌드가 -ldflags 로 덮어쓴다.
var Version = "dev"

// Server 는 프록시 하나. 세션 상태는 요청마다 디스크에서 읽으므로 프로세스가 다시 떠도 이어진다.
type Server struct {
	upstream *url.URL
	stateDir string
	proxy    *httputil.ReverseProxy
	client   *http.Client
	logf     func(format string, args ...any)
	// shortcut: 세션 상태를 읽고 고치고 쓰는 구간을 프로세스 전체 잠금 하나로 막는다(상류 호출 중에는 잡지 않는다).
	// 세션이 아주 많아져 서로 기다리게 되면 세션별 잠금으로 바꾼다.
	mu sync.Mutex
}

// New 는 upstream(예: https://api.anthropic.com)으로 넘기는 프록시를 만든다. 상태는 stateDir 아래에 둔다.
func New(upstream, stateDir string) (*Server, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("bad upstream URL %q", upstream)
	}
	s := &Server{upstream: u, stateDir: stateDir, logf: log.Printf}
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u) // Host 도 상류 것으로 바뀐다. X-Forwarded-* 는 붙이지 않는다.
		},
		FlushInterval: -1, // SSE 를 모으지 않고 바로 흘린다
		ErrorLog:      log.Default(),
	}
	// 응답 전체에 시간 제한을 두지 않는다: 스트리밍 응답은 몇 분씩 이어진다.
	s.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !loopbackHost(r.Host) {
		// 웹 페이지가 DNS 재바인딩으로 이 포트를 부르지 못하게.
		http.Error(w, "baton-fold only answers on loopback", http.StatusForbidden)
		return
	}
	if r.URL.Path == HealthPath {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"pid":%d,"version":%q}`+"\n", os.Getpid(), Version)
		return
	}
	// 관찰 모드로 띄운 탭의 요청: 주소 머리만 떼면 나머지는 평소와 같은 경로다.
	rest, observe := strings.CutPrefix(r.URL.Path, ObservePath+"/")
	if observe {
		r.URL.Path, r.URL.RawPath = "/"+rest, ""
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" && r.Header.Get("Content-Encoding") == "" {
		// 세션 ID 가 없거나 파일 이름으로 못 쓸 값이면 접지 않고 그대로 넘긴다.
		if sid := r.Header.Get(sessionHeader); validSID(sid) {
			s.messages(w, r, sid, observe)
			return
		}
	}
	s.proxy.ServeHTTP(w, r)
}

func loopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// sidRE: 세션 ID 는 상태 파일 이름이 된다. 슬래시·와일드카드·.. 가 못 들어오게 좁힌다(baton 의 validSID 와 같은 규칙).
var sidRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,127}$`)

func validSID(s string) bool { return sidRE.MatchString(s) && !strings.Contains(s, "..") }

// StateDir 은 세션 상태를 두는 폴더(~/.local/state/orca-baton/fold). baton 의 stateDir 과 같은 규칙.
func StateDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		h := os.Getenv("HOME")
		if h == "" {
			h, _ = os.UserHomeDir()
		}
		base = filepath.Join(h, ".local", "state")
	}
	return filepath.Join(base, "orca-baton", "fold")
}

// Main 은 baton-fold 바이너리의 진입점. 127.0.0.1 에서만 듣는다.
func Main(argv []string) int {
	fs := flag.NewFlagSet("baton-fold", flag.ContinueOnError)
	port := fs.Int("port", DefaultPort, "port on 127.0.0.1 (0 picks a free one)")
	upstream := fs.String("upstream", "", "upstream API base URL (default $BATON_FOLD_UPSTREAM, then "+defaultUpstream+")")
	version := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(argv[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *version {
		fmt.Println("baton-fold " + Version)
		return 0
	}
	up := *upstream
	if up == "" {
		up = os.Getenv("BATON_FOLD_UPSTREAM")
	}
	if up == "" {
		up = defaultUpstream
	}
	s, err := New(up, StateDir())
	if err != nil {
		fmt.Fprintln(os.Stderr, "✗ "+err.Error())
		return 2
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "✗ "+err.Error()) // 이미 떠 있는 baton-fold 가 포트를 쥐고 있으면 여기서 끝난다
		return 1
	}
	log.Printf("baton-fold %s listening on %s, upstream %s, state %s", Version, ln.Addr(), s.upstream, s.stateDir)
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "✗ "+err.Error())
		return 1
	}
	return 0
}
