package baton

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/juunghyun/orca-baton/internal/fold"
)

// 컨텍스트 접기(실험 기능): 계정에 fold 를 켜면 claude 의 API 요청이 baton-fold 프록시를 거친다.
// 프록시는 baton 과 다른 프로세스다. 띄우지 못하거나 죽어도 baton 과 claude 는 그대로 돈다.

// foldStartWait: 새로 띄운 baton-fold 가 답하기를 기다리는 시간.
var foldStartWait = 3 * time.Second

func foldURL() string {
	port := fold.DefaultPort
	if n, err := strconv.Atoi(os.Getenv("BATON_FOLD_PORT")); err == nil && n > 0 {
		port = n
	}
	return "http://127.0.0.1:" + strconv.Itoa(port)
}

// foldPID 는 url 에서 baton-fold 가 답하면 그 pid, 아니면 0.
func foldPID(url string) int {
	client := http.Client{Timeout: 500 * time.Millisecond}
	res, err := client.Get(url + fold.HealthPath)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	var h struct {
		OK  bool `json:"ok"`
		PID int  `json:"pid"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&h) != nil || !h.OK {
		return 0
	}
	return h.PID
}

func foldBin() (string, error) {
	if p := os.Getenv("BATON_FOLD_BIN"); p != "" {
		return p, nil
	}
	if self, err := os.Executable(); err == nil {
		if p := filepath.Join(filepath.Dir(realpath(self)), "baton-fold"); fileMode(p)&0o111 != 0 {
			return p, nil
		}
	}
	if p, err := exec.LookPath("baton-fold"); err == nil {
		return p, nil
	}
	return "", errors.New(L("baton-fold isn't installed next to baton or on PATH", "baton-fold 가 baton 옆에도 PATH 에도 없습니다"))
}

func fileMode(p string) os.FileMode {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return 0
	}
	return fi.Mode()
}

// ensureFold 는 떠 있는 baton-fold 에 붙거나 새로 띄운다. → 프록시 주소
func ensureFold() (string, error) {
	url := foldURL()
	if foldPID(url) != 0 {
		return url, nil
	}
	bin, err := foldBin()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(stateDir(), "fold")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	logf, err := os.OpenFile(filepath.Join(dir, "daemon.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer logf.Close()
	cmd := exec.Command(bin, "--port", strings.TrimPrefix(url, "http://127.0.0.1:"))
	cmd.Stdout, cmd.Stderr = logf, logf
	// 탭이 닫혀도 다른 탭이 쓰고 있을 수 있다: 세션을 떼어 터미널 신호가 닿지 않게 한다.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// 프록시는 요청에 실려 온 인증 헤더만 넘긴다. 오래 사는 프로세스에 키를 물려주지 않는다.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(authOverrides, k)
	})
	if err := cmd.Start(); err != nil {
		return "", err
	}
	go cmd.Wait() // 좀비를 남기지 않는다. 다른 탭이 먼저 포트를 잡았으면 이쪽은 바로 끝난다
	// 포트를 쥐고 답하지 않는 프로세스가 있어도 claude 실행을 foldStartWait 넘게 붙잡지 않는다.
	for deadline := time.Now().Add(foldStartWait); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if foldPID(url) != 0 {
			return url, nil
		}
	}
	return "", fmt.Errorf(L("baton-fold didn't come up on %s (see %s)", "baton-fold 가 %s 에서 뜨지 않았습니다 (%s 참고)"), url, tilde(logf.Name()))
}

// foldEnv 는 접기를 켠 계정으로 claude 를 띄울 때 더할 환경 변수. 프록시를 쓸 수 없으면 경고만 하고
// nil 을 돌려준다: claude 는 접기 없이 그대로 뜬다.
func foldEnv(acc Account) []string {
	if !acc.Fold {
		return nil
	}
	base, set := acc.Env["ANTHROPIC_BASE_URL"]
	if !set {
		base = os.Getenv("ANTHROPIC_BASE_URL")
	}
	if base == foldURL() || base == foldURL()+fold.ObservePath {
		return nil // 이미 프록시를 가리킨다(접기를 켠 claude 안에서 다시 띄운 경우)
	}
	if base != "" {
		fmt.Fprintln(os.Stderr, L("! [baton] ANTHROPIC_BASE_URL is already set; starting without context folding.",
			"! [baton] ANTHROPIC_BASE_URL 이 이미 있어 컨텍스트 접기 없이 실행합니다."))
		return nil
	}
	url, err := ensureFold()
	if err != nil {
		fmt.Fprintf(os.Stderr, L("! [baton] context folding is off for this run: %v\n", "! [baton] 이번 실행은 컨텍스트 접기 없이 갑니다: %v\n"), err)
		return nil
	}
	if acc.FoldObserve {
		url += fold.ObservePath // 프록시는 이 머리가 붙은 요청을 고치지 않고 사용량만 기록한다
	}
	// Claude Code 는 다른 주소로 보낼 때 요청 종류 헤더(x-claude-code-request-class)를 빼는데, 이 값이 있으면 붙인다.
	// 프록시가 서브에이전트 요청을 가려내는 데 쓴다(bili src/launcher.ts 의 claude 설정과 같다).
	return []string{"ANTHROPIC_BASE_URL=" + url, "CLAUDE_CODE_GATEWAY_HINT_HEADERS=1"}
}

// watchFold 는 claude 가 도는 동안 프록시가 죽으면 다시 띄운다. claude 는 실패한 요청을 스스로 다시 보낸다.
func watchFold(done <-chan struct{}) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if _, err := ensureFold(); err != nil {
				return // 다시 띄울 수 없으면 그만둔다: 계속하면 5초마다 실패한 프로세스와 로그만 쌓인다
			}
		}
	}
}

// setFold 는 `baton set fold <계정> on|off|observe`.
func (c *Config) setFold(name, mode string) int {
	i := slices.IndexFunc(c.Accounts, func(a Account) bool { return a.Name == strings.ToLower(strings.TrimSpace(name)) })
	if i < 0 {
		return fail(fmt.Errorf(L("no account %q", "%q 계정이 없습니다"), name))
	}
	c.Accounts[i].Fold, c.Accounts[i].FoldObserve = mode != "off", mode == "observe"
	if err := c.save(); err != nil {
		return fail(err)
	}
	switch mode {
	case "observe":
		fmt.Printf(L("✓ fold observe for %s: requests go out unchanged and only token usage is recorded. It applies to Claude Code tabs opened from now on.\n",
			"✓ %s 계정을 관찰 모드로 뒀습니다: 요청은 고치지 않고 토큰 사용량만 기록합니다. 지금부터 여는 Claude Code 탭에 적용됩니다.\n"), c.Accounts[i].Name)
	case "on":
		fmt.Printf(L("✓ fold on for %s (experimental). It applies to Claude Code tabs opened from now on.\n",
			"✓ %s 계정의 컨텍스트 접기를 켰습니다(실험 기능). 지금부터 여는 Claude Code 탭에 적용됩니다.\n"), c.Accounts[i].Name)
	default:
		fmt.Printf(L("✓ fold off for %s. Tabs already open keep using it until they are restarted.\n",
			"✓ %s 계정의 컨텍스트 접기를 껐습니다. 이미 열린 탭은 다시 띄울 때까지 그대로입니다.\n"), c.Accounts[i].Name)
	}
	return 0
}
