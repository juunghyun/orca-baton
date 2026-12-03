package fold

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"strings"
)

// rules.txt 는 system 뒤에 붙이는 고정 글. 뒤쪽 두 절(Compression Philosophy, HOW TO COMPRESS)은
// billion-context 의 kernel/src/compression-rules.ts 를 글자 그대로 옮긴 것이다(THIRD_PARTY_NOTICES.md).
// 상수라서 매 턴 같은 바이트가 나간다: 여기에 턴마다 달라지는 값을 넣으면 프롬프트 캐시가 깨진다.
//
//go:embed rules.txt
var rulesFile string

var rulesText = strings.TrimRight(rulesFile, "\n")

// 도구 설명은 bili kernel/src/compress-tools.ts 의 것. decompress 는 이 프록시의 동작(읽기는 파일로, restore 는 블록을 끈다)에 맞게 고쳤다.
const (
	compressDesc = "Replace consumed conversation ranges with self-contained summaries you write, identified by their refs. content = ONE plain string holding ALL ranges — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary. Batch multiple ranges into ONE call — do not split into one call per range. Use when content is genuinely consumed."
	contentDesc  = "ONE plain string holding ALL ranges to compress — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary markdown. Batch multiple ranges into ONE call — do not split into one call per range."
	restoreDesc  = "Returns the original messages of a previously compressed block. Use when you need exact details lost in compression. The block stays folded: a small block comes back as this tool's result, a larger one is saved to a file you read or search with your own file tools. Set restore to true only when you need the whole range back in the conversation in its original place; every original message is then sent again on each later request."
	restoreArg   = "Put the block's original messages back in the conversation instead of returning them (default false)"
)

var toolDefs = [][]byte{
	[]byte(`{"name":"` + compressTool + `","description":` + string(quote(compressDesc)) +
		`,"input_schema":{"type":"object","properties":{"content":{"type":"string","description":` + string(quote(contentDesc)) + `}},"required":["content"]}}`),
	[]byte(`{"name":"` + decompressTool + `","description":` + string(quote(restoreDesc)) +
		`,"input_schema":{"type":"object","properties":{"blockId":{"type":"string","description":"Block ID to decompress (e.g. b5)"},"restore":{"type":"boolean","description":` +
		string(quote(restoreArg)) + `}},"required":["blockId"]}}`),
}

// withTools 는 클라이언트 도구 뒤에 두 도구를 붙인다(bili inject.ts). 클라이언트 도구의 바이트는 그대로다.
func withTools(tools json.RawMessage) json.RawMessage {
	for _, d := range toolDefs {
		tools = appendBlock(tools, d)
	}
	return tools
}

// withRules 는 system 뒤에 규칙 글을 붙인다(bili util.ts appendSystemText): 배열이면 cache_control 없는
// 마지막 text 블록으로, 문자열이면 "\n\n---\n\n" 로 이어서. 클라이언트가 보낸 부분의 바이트는 그대로 둔다.
func withRules(system json.RawMessage) json.RawMessage {
	c := bytes.TrimSpace(system)
	switch {
	case len(c) >= 2 && c[0] == '[':
		return appendBlock(c, textBlock(rulesText))
	case len(c) > 2 && c[0] == '"':
		return append(c[:len(c)-1:len(c)-1], quote("\n\n---\n\n" + rulesText)[1:]...)
	}
	return quote(rulesText) // 없음, null, 빈 문자열
}
