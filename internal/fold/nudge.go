package fold

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// 쪽지를 보이는 기준. bili decideNudge 의 평상시 구간(growth band)만 옮겼다.
const (
	nudgeMinUsage  = 0.45   // nudge.minContextLimitPct: 창의 이 비율을 넘어야 한다
	nudgeMaxStart  = 150000 // 창이 커도 여기서부터는 본다(bili 에는 없다): 1M 창의 45% 는 45만이고, 그때까지 요청마다 그만큼을 다시 읽는다
	nudgeMass      = 50000  // growthFloor: 접을 수 있는 양이 이만큼 쌓여야 한다
	nudgeRegrowth  = 22500  // max(minGrowthFloor, minGrowthRatio 0.45 × 50000): 무시된 쪽지를 다시 보이기까지의 성장
	defaultWindow  = 200000 // 창 크기를 알 수 없을 때
	maxNudgeRanges = 30
	maxNudgeBlocks = 8
)

var windowRE = regexp.MustCompile(`context-(\d+)m`)

// windowOf 는 이 요청의 컨텍스트 창 크기(토큰). 1M 창은 anthropic-beta 의 context-1m-… 로 알 수 있다.
func windowOf(h http.Header) int {
	if n, _ := strconv.Atoi(os.Getenv("BATON_FOLD_WINDOW")); n > 0 {
		return n
	}
	if m := windowRE.FindStringSubmatch(strings.Join(h.Values("Anthropic-Beta"), ",")); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n * 1000000
	}
	return defaultWindow
}

// est 는 지금 보이는 대화(요약 + 접히지 않은 메시지)의 추정 토큰.
func (c *conv) est() (n int) {
	for i, m := range c.msgs {
		switch b := c.cover[i]; {
		case b == nil:
			n += m.tokens
		case i == 0 || c.cover[i-1] != b:
			n += estTokens(b.text())
		}
	}
	return n
}

// candidate 는 접을 수 있는 구간 하나(위치 i..j).
type candidate struct{ i, j, tokens, toolTokens, chars, users int }

// candidates 는 보호되지 않고 아직 접히지 않은 구간들, 오래된 것부터. 사용자 질문에서 끊되,
// 혼자서는 compress 가 받지 않을 작은 조각(minRangeChars 미만)은 이웃과 합친다.
func (c *conv) candidates() []candidate {
	var out []candidate
	var cur *candidate
	flush := func() {
		if cur == nil {
			return
		}
		if n := len(out); cur.chars < minRangeChars && n > 0 && out[n-1].j+1 == cur.i {
			out[n-1].j, out[n-1].tokens, out[n-1].toolTokens = cur.j, out[n-1].tokens+cur.tokens, out[n-1].toolTokens+cur.toolTokens
			out[n-1].chars, out[n-1].users = out[n-1].chars+cur.chars, out[n-1].users+cur.users
		} else if cur.chars >= minRangeChars {
			out = append(out, *cur)
		}
		cur = nil
	}
	for i, m := range c.msgs {
		if c.prot[i] || c.cover[i] != nil {
			flush()
			continue
		}
		if cur != nil && m.pureAsk && cur.chars >= minRangeChars {
			flush()
		}
		if cur == nil {
			cur = &candidate{i: i}
		}
		cur.j, cur.tokens, cur.toolTokens, cur.chars = i, cur.tokens+m.tokens, cur.toolTokens+m.toolTokens, cur.chars+m.chars
		if m.role == "user" && m.asks {
			cur.users++
		}
	}
	flush()
	return out
}

// nudge 는 이번 요청에만 붙일 쪽지 글. 붙일 때가 아니면 "" 이다. ln 의 기준값을 고친다.
// 크기는 상류가 알려준 마지막 usage 에 그 뒤로 늘어난 추정치를 더한 값으로 본다(usage 가 없으면 추정치만).
// 쪽지에는 구간별 크기만 적고 창 사용 비율은 적지 않는다: 모델이 비율을 보고 서둘러 일을 끝내려 들기 때문이다.
func (c *conv) nudge(ln *lane, window int) string {
	now := c.est()
	if ln.Input > 0 {
		now = max(0, ln.Input+now-ln.Est)
	}
	if ln.Shown > now {
		ln.Shown = now // 접어서 줄었으면 기준도 내린다
	}
	cands := c.candidates()
	mass := 0
	for _, k := range cands {
		mass += k.tokens
	}
	if now < min(int(nudgeMinUsage*float64(window)), nudgeMaxStart) || mass < nudgeMass || (ln.Shown > 0 && now-ln.Shown < nudgeRegrowth) {
		return ""
	}
	ln.Shown = now

	var b strings.Builder
	b.WriteString("<system-reminder>\n[fold] This is an efficiency nudge to compress early and keep context lean — not an overflow warning.\n\n")
	fmt.Fprintf(&b, "Compressible ranges (%d, oldest first):\n", len(cands))
	for n, k := range cands {
		if n == maxNudgeRanges {
			rest := 0
			for _, r := range cands[n:] {
				rest += r.tokens
			}
			fmt.Fprintf(&b, "  …+%d more ranges (%s) — they reappear in later nudges\n", len(cands)-n, formatK(rest))
			break
		}
		tool := 0
		if k.tokens > 0 {
			tool = (100*k.toolTokens + k.tokens/2) / k.tokens
		}
		fmt.Fprintf(&b, "  %s–%s  %d msgs  %s [tool %d%% | text %d%%]", refName(c.msgs[k.i].ref), refName(c.msgs[k.j].ref), k.j-k.i+1, formatK(k.tokens), tool, 100-tool)
		if k.users > 0 {
			fmt.Fprintf(&b, " · %d user msg%s", k.users, map[bool]string{true: "s"}[k.users > 1])
		}
		b.WriteString("\n")
	}
	var spans []string
	for i, blk := range c.cover {
		if blk != nil && (i == 0 || c.cover[i-1] != blk) {
			spans = append(spans, blk.ID+"="+blk.label())
		}
	}
	if n := len(spans); n > 0 {
		older := ""
		if n > maxNudgeBlocks {
			older, spans = fmt.Sprintf("…+%d older · ", n-maxNudgeBlocks), spans[n-maxNudgeBlocks:]
		}
		fmt.Fprintf(&b, "\nActive blocks (%d): %s%s\n", n, older, strings.Join(spans, " · "))
	}
	// 아래 두 문단은 bili nudge-text.ts 의 문구다.
	b.WriteString("\n💡 If you compress, fold the ranges you keep in ONE call — ONE plain string holding every range, each block starting with its 'mNNNNN–mNNNNN topic' header line (a valid JSON string: \\\" and \\n). Ranges the task still needs can wait — they reappear in later nudges.\n\n")
	b.WriteString("Write the summary ONLY as the `compress` tool's `content` argument. Never emit `<analysis>` or `<summary>` tags in your reply text — they are not parsed, and a reply without a tool call ends the turn.\n</system-reminder>")
	return b.String()
}

// withNudge 는 쪽지를 user 메시지 하나로 대화 끝에 끼운다: 끝에 붙은 system 역할 메시지들 앞, 마지막 user 메시지 뒤
// (bili inject.ts). 끝이 user 메시지가 아니면(assistant 로 끝나는 요청) 끼우지 않는다.
func (c *conv) withNudge(view []json.RawMessage, ln *lane, window int) []json.RawMessage {
	tail := 0
	for tail < len(c.msgs) && c.msgs[len(c.msgs)-1-tail].role == "system" {
		tail++
	}
	if tail == len(c.msgs) || c.msgs[len(c.msgs)-1-tail].role != "user" {
		return view
	}
	text := c.nudge(ln, window)
	if text == "" {
		return view
	}
	at := len(view) - tail
	out := append(make([]json.RawMessage, 0, len(view)+1), view[:at]...)
	out = append(out, json.RawMessage(`{"role":"user","content":[`+string(textBlock(text))+`]}`))
	return append(out, view[at:]...)
}
