package fold

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ObservePath 는 관찰 모드의 주소 머리. baton 이 ANTHROPIC_BASE_URL 을 http://127.0.0.1:<포트>/__fold/observe 로
// 주면 그 탭의 요청은 고치지 않고 사용량만 기록한다. 프록시 하나를 여러 탭이 같이 쓰므로 모드는 요청 주소로 가른다.
const ObservePath = "/__fold/observe"

// usageRec 은 사용량 기록 한 줄(<세션 ID>.usage.jsonl). 상류 응답 하나에 한 줄이고, 0 인 값은 적지 않는다.
// 접기가 실제로 얼마를 아끼고 얼마를 다시 쓰게 하는지는 이 기록으로만 알 수 있다.
type usageRec struct {
	T          string   `json:"t"`
	Lane       string   `json:"lane,omitempty"`  // 대화(첫 메시지 해시)
	Mode       string   `json:"mode,omitempty"`  // "observe": 요청을 고치지 않았다
	Model      string   `json:"model,omitempty"` // 요청의 model
	Round      int      `json:"round,omitempty"` // 클라이언트 요청 하나 안에서 몇 번째 상류 응답인지
	Input      int      `json:"input,omitempty"` // 캐시 밖 입력 토큰
	CacheRead  int      `json:"cache_read,omitempty"`
	CacheWrite int      `json:"cache_write,omitempty"`
	Write1h    int      `json:"cache_write_1h,omitempty"` // cache_write 중 1시간짜리
	Output     int      `json:"output,omitempty"`
	Est        int      `json:"est,omitempty"`    // 보낸 대화의 로컬 추정 토큰
	Hidden     int      `json:"hidden,omitempty"` // 접혀서 보내지 않은 양(원문 − 요약, 추정)
	Blocks     int      `json:"blocks,omitempty"` // 그 요청에 적용된 블록 수
	Mass       int      `json:"mass,omitempty"`   // 아직 접을 수 있는 양(추정)
	Nudge      bool     `json:"nudge,omitempty"`  // 쪽지를 붙였다(관찰 모드: 붙였을 것이다)
	Calls      []string `json:"calls,omitempty"`  // 이 응답에서 프록시가 실행한 도구. 실패는 ":failed", 접은 것이 없으면 ":noop"
	Skip       string   `json:"skip,omitempty"`   // 손대지 않고 넘긴 이유(subagent). 이때는 사용량을 모른다
	Agent      string   `json:"agent,omitempty"`
}

// measure 는 보낼 대화의 크기를 채운다.
func (rec *usageRec) measure(c *conv) {
	rec.Est, rec.Hidden, rec.Blocks, rec.Mass = c.est(), 0, 0, 0
	for i, b := range c.cover {
		if b != nil && (i == 0 || c.cover[i-1] != b) {
			rec.Hidden += b.Tokens - estTokens(b.text())
			rec.Blocks++
		}
	}
	for _, k := range c.candidates() {
		rec.Mass += k.tokens
	}
}

// answered 는 상류 응답에서 읽은 값을 채운다.
func (rec *usageRec) answered(n int, rd *round) {
	rec.Round = n
	rec.Input = max(0, rd.usage.int("input_tokens"))
	rec.CacheRead = max(0, rd.usage.int("cache_read_input_tokens"))
	rec.CacheWrite = max(0, rd.usage.int("cache_creation_input_tokens"))
	rec.Write1h = max(0, rd.usage.sub("cache_creation").int("ephemeral_1h_input_tokens"))
	rec.Output = max(0, rd.delta.sub("usage").int("output_tokens"))
	rec.Calls = nil
	for i, b := range rd.calls {
		name := b.start.str("name")
		switch {
		case strings.Contains(rd.results[i], "FAILED"):
			name += ":failed"
		case strings.Contains(rd.results[i], "no-op"):
			name += ":noop"
		}
		rec.Calls = append(rec.Calls, name)
	}
}

// logUsage 는 사용량 기록에 한 줄을 덧붙인다. 못 써도 대화에는 지장이 없다.
func (s *Server) logUsage(sid string, rec usageRec) {
	rec.T = time.Now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = os.MkdirAll(s.stateDir, 0o700); err == nil {
		var f *os.File
		if f, err = os.OpenFile(filepath.Join(s.stateDir, sid+".usage.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, err = f.Write(append(line, '\n'))
			f.Close()
		}
	}
	if err != nil {
		s.logf("fold %s: usage log: %v", sid, err)
	}
}
