package fold

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const stateVersion = 1

// state 는 세션 하나의 상태 파일(<세션 ID>.json). 계정과 무관하게 세션 ID 로만 찾으므로
// baton 의 /swap(같은 세션 ID 로 --resume) 뒤에도 번호와 접은 구간이 이어진다.
type state struct {
	Version   int              `json:"version"`
	Next      int              `json:"next"` // 다음 메시지 번호. 줄어들지 않는다(번호 재사용 금지)
	Refs      map[string]int   `json:"refs"` // 내용 해시 → 메시지 번호
	NextBlock int              `json:"nextBlock"`
	Blocks    []*blockRec      `json:"blocks,omitempty"`
	Lanes     map[string]*lane `json:"lanes,omitempty"` // 대화(첫 메시지 해시)별 크기 기록
}

// blockRec 은 접은 구간 하나. 꺼진(Active=false) 블록도 지우지 않는다.
type blockRec struct {
	ID      string `json:"id"`
	Members []int  `json:"members"` // 접힌 메시지 번호, 순서대로
	Topic   string `json:"topic,omitempty"`
	Summary string `json:"summary"`
	Tokens  int    `json:"tokens"` // 접힌 원문의 추정 토큰
	Created string `json:"created"`
	Active  bool   `json:"active"`
}

type lane struct {
	Input int `json:"input"` // 마지막 상류 usage 의 입력 합계
	Est   int `json:"est"`   // 그 요청을 로컬에서 어림한 값(둘의 비율로 어림을 보정한다)
	Shown int `json:"shown"` // 쪽지를 마지막으로 보였을 때의 크기. 0 이면 기준 없음
}

// lane 은 대화(첫 메시지 해시)의 크기 기록. 없으면 만든다.
func (st *state) lane(key string) *lane {
	if st.Lanes[key] == nil {
		st.Lanes[key] = &lane{}
	}
	return st.Lanes[key]
}

func (s *Server) statePath(sid string) string { return filepath.Join(s.stateDir, sid+".json") }

func loadState(path string) (*state, error) {
	st := &state{Version: stateVersion, Next: 1, NextBlock: 1, Refs: map[string]int{}, Lanes: map[string]*lane{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	// 깨졌거나 모르는 판의 상태를 빈 상태로 덮어쓰지 않는다: 호출한 쪽이 이 요청을 그대로 통과시킨다.
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if st.Version != stateVersion || st.Next < 1 || st.NextBlock < 1 {
		return nil, fmt.Errorf("%s: unsupported state (version %d)", path, st.Version)
	}
	if st.Refs == nil {
		st.Refs = map[string]int{}
	}
	if st.Lanes == nil {
		st.Lanes = map[string]*lane{}
	}
	return st, nil
}

func (st *state) save(path string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

// writeFileAtomic 은 같은 폴더의 임시 파일에 쓰고 rename 한다. 중간에 죽어도 원본은 온전하다.
func writeFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 뒤엔 없는 파일이라 무해하다
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// number 는 메시지마다 번호를 채운다. 아는 해시면 예전 번호, 처음 보는 해시면 mint 일 때만 새 번호.
// 클라이언트는 매 턴 원본 대화 전체를 다시 보내므로 같은 메시지는 같은 해시, 같은 번호가 된다.
func (st *state) number(msgs []*msg, mint bool) (changed bool) {
	for _, m := range msgs {
		if n, ok := st.Refs[m.hash]; ok {
			m.ref = n
		} else if mint {
			m.ref = st.Next
			st.Refs[m.hash] = st.Next
			st.Next++
			changed = true
		}
	}
	return changed
}
