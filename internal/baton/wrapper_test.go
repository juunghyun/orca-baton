package baton

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestWrapperPicksAccountArgsAndEnv(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(func(c *Config) {
		c.SkipPermissions = true
		c.Accounts[1].Args = []string{"--model", "opus"}
		c.Accounts[1].Env = map[string]string{"X_ACCT": "p"}
	})
	rc, log := s.run(s.mkdir("personal/proj"), []string{"CLAUDE_CONFIG_DIR=/bogus", "ANTHROPIC_API_KEY=leak"},
		"claude", "--plugin-dir", "/x", "hello")
	want := "run cfg=" + s.path(".claude-accounts/personal") + " acct=personal name= args=[--model][opus][--dangerously-skip-permissions][--plugin-dir][/x][hello]"
	if rc != 0 || len(runs(log)) != 1 || runs(log)[0] != want {
		t.Fatalf("rc=%d\n got %q\nwant %q", rc, log, want)
	}

	// 기본 계정은 CLAUDE_CONFIG_DIR 없이. 권한 인자를 직접 주면 건너뛰기를 붙이지 않는다. 종료 코드는 그대로.
	rc, log = s.run(s.mkdir("elsewhere"), []string{"CLAUDE_CONFIG_DIR=/bogus", "FAKE_RC=7"}, "--permission-mode", "plan")
	if want := "run cfg= acct=team name= args=[--permission-mode][plan]"; rc != 7 || runs(log)[0] != want {
		t.Fatalf("rc=%d log=%q", rc, log)
	}

	// baton <계정> 은 규칙을 덮어쓴다. 다른 계정에만 있는 대화를 --resume 하면 먼저 복사한다.
	s.write(".claude/projects/-w/sid-9.jsonl", "{\"a\":1}\n")
	rc, log = s.run(s.path("elsewhere"), nil, "personal", "--resume", "sid-9")
	if rc != 0 || !strings.Contains(runs(log)[0], "acct=personal") || s.read(".claude-accounts/personal/projects/-w/sid-9.jsonl") != "{\"a\":1}\n" {
		t.Fatalf("explicit resume: rc=%d log=%q", rc, log)
	}
}

func TestOrcaLinkAndOneShot(t *testing.T) {
	s := newSandbox(t)
	s.twoAccounts(func(c *Config) {
		c.SkipPermissions = true
		c.Accounts[1].Args = []string{"--model", "opus"}
	})
	link := s.path("orca-bin/claude")
	s.mkdir("orca-bin")
	if err := os.Symlink(batonBin, link); err != nil {
		t.Fatal(err)
	}
	dir := s.mkdir("personal/proj")
	cfg := "run cfg=" + s.path(".claude-accounts/personal") + " acct=personal name= args="

	// claude 라는 이름으로 불리면 래퍼: 규칙 계정, 계정 인자, 권한 건너뛰기.
	rc, log := s.runAs(link, dir, nil, "--plugin-dir", "/x")
	if want := cfg + "[--model][opus][--dangerously-skip-permissions][--plugin-dir][/x]"; rc != 0 || len(runs(log)) != 1 || runs(log)[0] != want {
		t.Fatalf("link: rc=%d\n got %q\nwant %q", rc, log, want)
	}

	// Orca 일회성 호출(-p, --version)은 계정과 계정 인자만. 권한 건너뛰기를 붙이지 않고 종료 코드는 그대로.
	rc, log = s.runAs(link, dir, []string{"FAKE_RC=3"}, "-p", "--output-format", "stream-json")
	if want := cfg + "[--model][opus][-p][--output-format][stream-json]"; rc != 3 || len(runs(log)) != 1 || runs(log)[0] != want {
		t.Fatalf("-p: rc=%d\n got %q\nwant %q", rc, log, want)
	}
	if rc, log = s.runAs(link, dir, nil, "--version"); rc != 0 || runs(log)[0] != cfg+"[--model][opus][--version]" {
		t.Fatalf("--version: rc=%d log=%q", rc, log)
	}
}

// 업데이트는 옆 폴더에 깔고 바꿔 끼운다: 설치 중에도 지금 claude 가 남아 있어야 하고, 남이 설치 중이면 기다리지 않는다.
func TestClaudeUpdateKeepsBinaryDuringInstall(t *testing.T) {
	tmp := t.TempDir()
	prefix, state, fake := tmp+"/prefix", tmp+"/state", tmp+"/fakebin"
	os.MkdirAll(fake, 0o755)
	os.WriteFile(fake+"/npm", []byte(`#!/bin/bash
dir=$4; ver=${5##*@}
[[ -x "$NPM_PREFIX/bin/claude" ]] || echo gone >> "$MARK"
p="$dir/lib/node_modules/@anthropic-ai/claude-code"
mkdir -p "$p/bin" "$dir/bin"
printf '{\n  "name": "x",\n  "version": "%s"\n}\n' "$ver" > "$p/package.json"
printf '#!/bin/sh\necho %s\n' "$ver" > "$p/bin/claude.exe"; chmod +x "$p/bin/claude.exe"
ln -sfn ../lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe "$dir/bin/claude"
`), 0o755)
	env := append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "NPM_PREFIX="+prefix, "XDG_STATE_HOME="+state, "MARK="+tmp+"/mark")
	run := func(args ...string) string {
		cmd := exec.Command("/bin/bash", args...)
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	run(fake+"/npm", "install", "-g", "--prefix", prefix, "pkg@1.0.0")
	os.Remove(tmp + "/mark")
	os.MkdirAll(state+"/orca-baton", 0o755)
	os.WriteFile(state+"/orca-baton/claude-latest", []byte("2.0.0\n"), 0o644)

	// 남이 설치 중(살아 있는 pid 가 락을 쥠)이면 기다리지 않고 지금 버전으로 넘긴다.
	os.MkdirAll(state+"/orca-baton/claude-update.lock", 0o755)
	os.WriteFile(state+"/orca-baton/claude-update.lock/pid", []byte(strconv.Itoa(os.Getpid())), 0o644)
	if out := run("-c", updateScript); !strings.Contains(out, "another tab is updating") {
		t.Fatalf("busy lock: %q", out)
	}
	os.RemoveAll(state + "/orca-baton/claude-update.lock")

	out := run("-c", updateScript)
	got, _ := exec.Command(prefix + "/bin/claude").Output()
	if string(got) != "2.0.0\n" {
		t.Fatalf("not updated: claude says %q, script said %q", got, out)
	}
	if mark, err := os.ReadFile(tmp + "/mark"); err == nil {
		t.Fatalf("claude went missing during install: %q", mark)
	}
	if _, err := os.Stat(prefix + "/.baton-claude-stage"); err == nil {
		t.Fatal("stage folder left behind")
	}
}

// 네이티브 설치본(…/claude/versions/<버전> 링크)이면 npm 이 아니라 `claude install <최신>` 으로 갱신한다.
func TestClaudeUpdateNative(t *testing.T) {
	tmp := t.TempDir()
	vers, bin, state := tmp+"/share/claude/versions", tmp+"/bin", tmp+"/state"
	os.MkdirAll(vers, 0o755)
	os.MkdirAll(bin, 0o755)
	os.MkdirAll(state+"/orca-baton", 0o755)
	// 가짜 네이티브 claude: install <v> 면 versions/<v> 를 만들고 링크를 바꾼다(진짜처럼 ln 후 mv 로 한 번에)
	os.WriteFile(vers+"/1.0.0", []byte(`#!/bin/bash
[[ $1 == install ]] || exit 1
cp "$0" "$VERS/$2"; ln -sfn "$VERS/$2" "$FAKEBIN/claude.new"; mv -f "$FAKEBIN/claude.new" "$FAKEBIN/claude"
`), 0o755)
	os.Symlink(vers+"/1.0.0", bin+"/claude")
	os.WriteFile(state+"/orca-baton/claude-latest", []byte("2.0.0\n"), 0o644)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "XDG_STATE_HOME=" + state, "VERS=" + vers, "FAKEBIN=" + bin, "HOME=" + tmp}
	run := func() string {
		cmd := exec.Command("/bin/bash", "-c", updateScript)
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	out := run()
	if got, _ := os.Readlink(bin + "/claude"); got != vers+"/2.0.0" {
		t.Fatalf("not updated: link -> %q, script said %q", got, out)
	}
	if _, err := os.Stat(state + "/orca-baton/update-failed"); err == nil {
		t.Fatal("failure mark left")
	}
	// 이미 최신이면 아무것도 안 한다(가짜 claude 는 install 외 인자에 1 을 돌려주지만 불리지도 않아야 한다)
	if out = run(); strings.Contains(out, "updating") {
		t.Fatalf("re-ran install when up to date: %q", out)
	}
}
