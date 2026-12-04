package baton

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStatuslineSharesRateLimits(t *testing.T) {
	s := newSandbox(t)
	c := s.twoAccounts(nil)
	t.Setenv("BATON_ACCOUNT", "team")
	soon := time.Now().Add(90 * time.Minute).Unix()
	in := `{"model":{"display_name":"Opus 5.5 (1M context)"},"effort":{"level":"high"},"context_window":{"used_percentage":12},
	        "rate_limits":{"five_hour":{"used_percentage":42,"resets_at":` + strconv.FormatInt(soon, 10) + `},"seven_day":{"used_percentage":10,"resets_at":` + strconv.FormatInt(soon, 10) + `}}}`
	var out bytes.Buffer
	c.statusline(strings.NewReader(in), &out)
	plain := ansiRE.ReplaceAllString(out.String(), "")
	for _, want := range []string{"●  team  │ 5h", "42%", "1w", "Opus 5.5[1M]", "high", "ctx 12%"} {
		if !strings.Contains(plain, want) {
			t.Errorf("HUD missing %q:\n%s", want, plain)
		}
	}
	if !fileExists(ratePath("team")) {
		t.Fatal("rate file not written")
	}

	t.Setenv("BATON_ACCOUNT", "personal")
	out.Reset()
	c.statusline(strings.NewReader(`{}`), &out)
	if plain = ansiRE.ReplaceAllString(out.String(), ""); !strings.Contains(plain, "↔ team 42%/10%") {
		t.Fatalf("other account line:\n%s", plain)
	}

	// 낡은 값엔 나이를, 리셋 시각이 지난 창엔 초기화 표시를.
	past := float64(time.Now().Add(-time.Minute).Unix())
	pct := 99.0
	f := rateFile{At: float64(time.Now().Add(-20 * time.Minute).Unix()), rateLimits: rateLimits{FiveHour: &rateWindow{Used: &pct, ResetsAt: &past}}}
	b, _ := json.Marshal(f)
	os.WriteFile(ratePath("team"), b, 0o600)
	out.Reset()
	c.statusline(strings.NewReader(`{}`), &out)
	if plain = ansiRE.ReplaceAllString(out.String(), ""); !strings.Contains(plain, "20m ago ") || !strings.Contains(plain, "team ↺/—") {
		t.Fatalf("stale/reset:\n%s", plain)
	}
}

// 나중에 응답을 받은 세션의 값이 이긴다. 쉬는 세션의 낡은 값은 더 커도 화면과 파일에 못 들어온다
// (2026-12-04 실측: 같은 주간 창 안에서 64% → 16% 로 내려갔다).
func TestStatuslineKeepsLatestRate(t *testing.T) {
	s := newSandbox(t)
	c := s.twoAccounts(nil)
	t.Setenv("BATON_ACCOUNT", "team")
	dir, reset := t.TempDir(), strconv.FormatInt(time.Now().Add(90*time.Minute).Unix(), 10)
	show := func(session string, pct int, respondedAgo time.Duration) string {
		p := filepath.Join(dir, session+".jsonl")
		os.WriteFile(p, []byte(`{"type":"assistant","timestamp":"`+time.Now().Add(-respondedAgo).UTC().Format(time.RFC3339)+`"}`+"\n"+
			`{"type":"user","timestamp":"`+time.Now().UTC().Format(time.RFC3339)+`"}`+"\n"), 0o600)
		var out bytes.Buffer
		c.statusline(strings.NewReader(`{"transcript_path":"`+p+`","rate_limits":{"seven_day":{"used_percentage":`+strconv.Itoa(pct)+`,"resets_at":`+reset+`}}}`), &out)
		return ansiRE.ReplaceAllString(out.String(), "")
	}
	show("idle", 64, 5*time.Hour)
	if plain := show("active", 16, time.Minute); !strings.Contains(plain, "16%") {
		t.Fatalf("the later response should win even when lower:\n%s", plain)
	}
	if plain := show("idle", 64, 5*time.Hour); !strings.Contains(plain, "16%") || strings.Contains(plain, "64%") {
		t.Fatalf("idle session should show the latest value:\n%s", plain)
	}
	var f rateFile
	if readJSON(ratePath("team"), &f); *f.SevenDay.Used != 16 {
		t.Fatalf("idle session overwrote the file: %v", *f.SevenDay.Used)
	}
}
