package fold

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strconv"
)

// event 는 SSE 이벤트 하나. raw 는 받은 바이트 그대로(끝의 빈 줄 포함)라서, 고치지 않는 이벤트는 raw 를 다시 쓴다.
type event struct {
	raw  []byte
	name string
	data []byte
}

type sseReader struct{ r *bufio.Reader }

// next 는 다음 이벤트. 스트림이 이벤트 중간에서 끊기면 받은 데까지를 io.ErrUnexpectedEOF 와 함께 돌려준다.
func (s *sseReader) next() (*event, error) {
	ev := &event{}
	for {
		line, err := s.r.ReadBytes('\n')
		ev.raw = append(ev.raw, line...)
		if err != nil {
			if len(ev.raw) == 0 {
				return nil, io.EOF
			}
			return ev, io.ErrUnexpectedEOF
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if ev.name == "" && ev.data == nil {
				continue // 이벤트 사이의 빈 줄이나 주석만 있던 덩어리: raw 에 실어 다음 이벤트와 함께 보낸다
			}
			return ev, nil
		}
		if v, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			ev.name = string(bytes.TrimPrefix(v, []byte(" ")))
		} else if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if ev.data != nil {
				ev.data = append(ev.data, '\n')
			}
			ev.data = append(ev.data, bytes.TrimPrefix(v, []byte(" "))...)
		}
	}
}

func sseEvent(name string, data []byte) []byte {
	return bytes.Join([][]byte{[]byte("event: " + name + "\ndata: "), data, []byte("\n\n")}, nil)
}

// reindex 는 이벤트의 블록 index 만 바꾼 바이트. 같은 값이면 받은 바이트 그대로다.
func (ev *event) reindex(d obj, from, to int) []byte {
	if from == to {
		return ev.raw
	}
	d.set("index", json.RawMessage(strconv.Itoa(to)))
	return sseEvent(ev.name, d.bytes())
}

// textBlockEvents 는 text 블록 하나를 통째로(시작·내용·끝) 만든다. 프록시가 실행한 도구의 영수증 줄에 쓴다.
func textBlockEvents(index int, text string) []byte {
	i := strconv.Itoa(index)
	return bytes.Join([][]byte{
		sseEvent("content_block_start", []byte(`{"type":"content_block_start","index":`+i+`,"content_block":{"type":"text","text":""}}`)),
		sseEvent("content_block_delta", bytes.Join([][]byte{[]byte(`{"type":"content_block_delta","index":` + i + `,"delta":{"type":"text_delta","text":`), quote(text), []byte(`}}`)}, nil)),
		sseEvent("content_block_stop", []byte(`{"type":"content_block_stop","index":`+i+`}`)),
	}, nil)
}

// field 값 꺼내기: 없거나 모양이 다르면 빈 값.
func (o obj) str(key string) string {
	var s string
	if v, ok := o.get(key); ok {
		json.Unmarshal(v, &s)
	}
	return s
}

func (o obj) sub(key string) obj {
	v, _ := o.get(key)
	sub, _ := parseObj(v)
	return sub
}

func (o obj) int(key string) int {
	n := -1
	if v, ok := o.get(key); ok {
		json.Unmarshal(v, &n)
	}
	return n
}
