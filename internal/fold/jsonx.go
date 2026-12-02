package fold

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// field·obj 는 키 순서와 값의 원문 바이트를 지키는 JSON 객체다. 고치지 않은 값은 클라이언트가 보낸 바이트
// 그대로 다시 나간다(캐시 접두사와 thinking 서명이 바이트에 묶여 있다).
type field struct {
	key string
	val json.RawMessage
}

type obj []field

func parseObj(raw []byte) (obj, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var o obj
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := t.(string)
		if !ok {
			return nil, fmt.Errorf("bad key %v", t)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o = append(o, field{k, v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON object")
	}
	return o, nil
}

func (o obj) get(key string) (json.RawMessage, bool) {
	for _, f := range o {
		if f.key == key {
			return f.val, true
		}
	}
	return nil, false
}

// set 은 있던 키면 제자리에서 바꾸고, 없으면 끝에 붙인다.
func (o *obj) set(key string, val json.RawMessage) {
	for i, f := range *o {
		if f.key == key {
			(*o)[i].val = val
			return
		}
	}
	*o = append(*o, field{key, val})
}

func (o obj) bytes() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(quote(f.key))
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// quote 는 JSON 문자열 리터럴. < > & 를 < 로 바꾸지 않는다(모델이 읽는 글이라 원문 그대로 둔다).
func quote(s string) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(s) // 문자열 인코딩은 실패하지 않는다
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func joinArr(items []json.RawMessage) json.RawMessage {
	return append(append([]byte{'['}, bytes.Join(asBytes(items), []byte{','})...), ']')
}

func asBytes(items []json.RawMessage) [][]byte {
	out := make([][]byte, len(items))
	for i, it := range items {
		out[i] = it
	}
	return out
}

// appendBlock 은 content 끝에 블록 하나를 붙인다. 문자열 content 는 text 블록 배열로 바꾼다.
// 있던 블록의 바이트는 건드리지 않는다. 배열도 문자열도 아니면 그대로 돌려준다.
func appendBlock(content json.RawMessage, blk []byte) json.RawMessage {
	c := bytes.TrimSpace(content)
	switch {
	case len(c) >= 2 && c[0] == '"':
		return bytes.Join([][]byte{[]byte(`[{"type":"text","text":`), c, []byte(`},`), blk, []byte(`]`)}, nil)
	case len(c) >= 2 && c[0] == '[' && c[len(c)-1] == ']':
		if len(bytes.TrimSpace(c[1:len(c)-1])) == 0 {
			return bytes.Join([][]byte{[]byte(`[`), blk, []byte(`]`)}, nil)
		}
		return bytes.Join([][]byte{c[:len(c)-1], []byte(`,`), blk, []byte(`]`)}, nil)
	}
	return content
}

func textBlock(text string) []byte {
	return bytes.Join([][]byte{[]byte(`{"type":"text","text":`), quote(text), []byte(`}`)}, nil)
}
