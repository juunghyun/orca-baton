package fold

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
)

const mediaTokens = 1500 // 이미지·문서 블록 하나의 어림. base64 길이로 세면 수십 배로 부풀어 보인다.

// msg 는 요청의 메시지 하나. raw 는 클라이언트가 보낸 바이트 그대로이고, 고치지 않는 메시지는 raw 가 다시 나간다.
type msg struct {
	raw     json.RawMessage
	fields  obj
	role    string
	content json.RawMessage
	opaque  bool // content 모양을 모른다(배열도 문자열도 아님): 번호표를 달지 않고 접지도 않는다

	hash string // 내용 해시. 한 요청에 같은 내용이 또 나오면 _n 이 붙는다
	ref  int    // 메시지 번호. 0 이면 아직 없다

	tokens     int // 추정 토큰
	toolTokens int // 그중 tool_use·tool_result 몫
	chars      int // 글자 수(최소 접기 크기 판정)

	uses    []string // 이 메시지가 부른 tool_use id
	results []string // 이 메시지가 답한 tool_use id
	asks    bool     // user 메시지에 tool_result 가 아닌 블록이 있다
	pureAsk bool     // user 메시지에 tool_result 가 하나도 없다(사람이 친 질문)
}

func parseMessages(raw json.RawMessage) ([]*msg, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	seen := map[string]int{}
	out := make([]*msg, 0, len(items))
	for _, it := range items {
		f, err := parseObj(it)
		if err != nil {
			return nil, err
		}
		m := &msg{raw: it, fields: f}
		if r, ok := f.get("role"); ok {
			json.Unmarshal(r, &m.role)
		}
		m.content, _ = f.get("content")
		m.analyze()
		// 같은 내용이 반복되면 n 번째에 _n (bili 의 ClusterCounter 와 같은 규칙). 대화는 뒤에만 붙으므로 n 은 턴이 바뀌어도 같다.
		n := seen[m.hash]
		seen[m.hash]++
		if n > 0 {
			m.hash += "_" + strconv.Itoa(n)
		}
		out = append(out, m)
	}
	return out, nil
}

// analyze 는 내용 해시와 크기를 구한다. 해시는 턴이 바뀌어도 같은 메시지면 같아야 한다:
// cache_control 은 턴마다 옮겨 다니고, 문자열 content 는 표시가 붙을 때 블록 배열로 바뀌며,
// thinking 블록은 클라이언트가 지난 턴 것을 뺄 수 있다. 셋 다 해시에 넣지 않는다.
func (m *msg) analyze() {
	var content any
	dec := json.NewDecoder(bytes.NewReader(m.content))
	dec.UseNumber()
	if dec.Decode(&content) != nil {
		content = nil
	}
	var blocks []any
	switch c := content.(type) {
	case string:
		blocks = []any{map[string]any{"type": "text", "text": c}}
	case []any:
		blocks = c
	default:
		m.opaque = true
	}
	h := sha256.New()
	io.WriteString(h, m.role)
	if m.opaque {
		h.Write([]byte{0})
		h.Write(m.content)
	}
	hasResult := false
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			m.opaque = true
			continue
		}
		typ, _ := bm["type"].(string)
		tok, tool := 0, false
		delete(bm, "cache_control") // 해시에도 크기에도 넣지 않는다: 번호표의 tokens 값이 턴마다 달라지면 안 된다
		switch typ {
		case "thinking":
			m.tokens += estTokens(str(bm["thinking"]))
			continue
		case "redacted_thinking":
			m.tokens += len(str(bm["data"])) / 4
			continue
		case "text":
			tok = m.count(str(bm["text"]))
		case "tool_use":
			m.uses = append(m.uses, str(bm["id"]))
			in, _ := json.Marshal(bm["input"])
			tok, tool = m.count(str(bm["name"]))+m.count(string(in)), true
		case "tool_result":
			m.results = append(m.results, str(bm["tool_use_id"]))
			hasResult, tool = true, true
			switch c := bm["content"].(type) {
			case string:
				tok = m.count(c)
			case []any:
				for _, part := range c {
					pm, _ := part.(map[string]any)
					delete(pm, "cache_control")
					if t, ok := pm["text"].(string); ok {
						tok += m.count(t)
					} else {
						tok += mediaTokens
					}
				}
			}
		case "image", "document":
			tok = mediaTokens
		default:
			raw, _ := json.Marshal(bm)
			tok = m.count(string(raw))
		}
		if typ != "tool_result" && m.role == "user" {
			m.asks = true
		}
		m.tokens += tok
		if tool {
			m.toolTokens += tok
		}
		canon, _ := json.Marshal(bm) // 키를 정렬해 쓰므로 키 순서가 달라도 같은 해시
		h.Write([]byte{0})
		h.Write(canon)
	}
	m.pureAsk = m.asks && !hasResult
	m.hash = hex.EncodeToString(h.Sum(nil))[:16]
}

func (m *msg) count(s string) int {
	m.chars += len([]rune(s))
	return estTokens(s)
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// estTokens 는 bili 의 defaultCountTokens 와 같은 어림: 한중일 글자는 1토큰, 나머지는 4글자에 1토큰.
func estTokens(s string) int {
	n, cjk := 0, 0
	for _, r := range s {
		n++
		if (r >= 0x4e00 && r <= 0x9fff) || (r >= 0x3040 && r <= 0x30ff) || (r >= 0xac00 && r <= 0xd7af) {
			cjk++
		}
	}
	return cjk + (n-cjk+3)/4
}

func formatK(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return strconv.Itoa(n)
}

func refName(n int) string { return fmt.Sprintf("m%05d", n) }

// tagged 는 번호표를 단 모습. user 메시지에만, 맨 끝 text 블록으로 단다(tool_result 는 맨 앞에 있어야 한다).
// assistant 메시지는 어떤 경우에도 바이트를 바꾸지 않는다: thinking 서명과 모델의 번호표 흉내를 피한다.
func (m *msg) tagged() json.RawMessage {
	if m.role != "user" || m.ref == 0 || m.opaque {
		return m.raw
	}
	f := slices.Clone(m.fields)
	tag := `<fold-ref tokens="` + formatK(m.tokens) + `">` + refName(m.ref) + `</fold-ref>`
	f.set("content", appendBlock(m.content, textBlock(tag)))
	return f.bytes()
}
