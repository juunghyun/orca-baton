#!/usr/bin/env bash
# baton 래퍼 전용(Go 판이 embed 해서 bash 로 돌린다, 켜짐 여부는 Go 가 본다): claude 실행 직전에 최신 버전을 확인하고, 있으면 npm 전역 설치를 갱신한다.
#
# 왜 있나: claude가 두 군데(npm 전역 / Homebrew cask) 깔려 있어 어느 쪽이 잡히느냐에 따라
# 옛 버전이 뜨고, 옛 버전은 새 모델(Fable 등)을 거부한다. "does not support this model" 사고.
# cc 는 항상 npm 전역 바이너리를 쓰고, 그걸 여기서 최신으로 맞춘다.
#
# 왜 락이 있나(2026-09-15): 탭이 여럿이면 cc 루프가 동시에 여기로 들어온다. 전부 설치를 걸면
# npm 이 reify 중에 ~/.npm-global/bin/claude 를 옆으로 치웠다가(mark retired) 다시 만든다.
# 그 찰나에 다른 탭의 cswap 이 미리 해석해 둔 절대경로로 exec 하면 ENOENT 로 죽는다
# (FileNotFoundError: '/Users/…/.npm-global/bin/claude'). 재운 세션을 깨우다 이 사고가 났다.
# → 락을 잡은 한 탭만 설치하고, 나머지는 기다렸다가 버전을 다시 본다(그때는 이미 최신이라 통과).
#   설치가 끝난 뒤엔 바이너리가 제자리에 돌아왔는지 확인하고 나서야 cswap 으로 넘어간다.
#
# 왜 옆 폴더에 까나(2026-12-15): 재부팅 뒤 Orca 가 탭을 한꺼번에 살려 부하가 큰 때, 제자리 설치가 claude 를 치워 둔 채
# 멈췄다. 나머지 탭은 락을 90초 기다리다 "PATH 에 claude 가 없습니다"로 죽었고, 기다리는 동안 켜져 있던 마우스 추적이
# ^[[<35;… 를 화면과 입력에 쏟았다. → 옆 폴더(STAGE)에 다 깔고 실행까지 확인한 뒤에만 바꿔 끼운다. 그래서 설치 중에도
#   지금 claude 는 그대로 쓸 수 있고, 다른 탭은 락을 기다리지 않고 바로 지금 버전으로 뜬다.
#
# 네이티브 설치본(2026-12-22): 12-15 사고 뒤 claude 가 네이티브판(~/.local/share/claude/versions/<버전>)으로 바뀌었는데
# 이 스크립트는 npm 판만 봐서 아무것도 안 했고, 네이티브 자체 업데이트는 꺼 둬서(DISABLE_AUTOUPDATER) 버전이 멈췄다.
# → 네이티브면 `claude install <버전>` 으로 갱신한다. 새 파일을 versions/ 에 받은 뒤 링크만 한 번에 바꿔서(실측: 110만 번 확인 중
#   빈 순간 0) 떠 있는 세션과 다른 탭은 영향이 없다. 실행 직전에 거는 이유는 npm 판과 같다(새 탭이 처음부터 새 모델을 안다).
#
# 항상 exit 0 — 업데이트 확인/설치 실패가 claude 실행을 막으면 안 된다.
# 끄기: baton.json autoUpdate=false (한 번만: CC_NO_UPDATE=1)

PKG="@anthropic-ai/claude-code"
NATIVE_DIST="https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases"
NATIVE=""
real="$(realpath "$(command -v claude 2>/dev/null)" 2>/dev/null)"
[[ -z "${NPM_PREFIX:-}" && "$real" == */claude/versions/* ]] && NATIVE=1   # NPM_PREFIX 를 받으면 npm 판(시험도 이걸로 npm 판을 고른다)
# npm 전역 경로: PATH 의 claude 가 npm 설치본이면 그 경로에서 바로 얻는다 (npm prefix -g 는 0.1초 걸린다).
if [[ -z "$NATIVE" && -z "${NPM_PREFIX:-}" ]]; then
  if [[ "$real" == */lib/node_modules/@anthropic-ai/claude-code/* ]]; then
    NPM_PREFIX="${real%%/lib/node_modules/*}"
  else
    NPM_PREFIX="$(npm prefix -g 2>/dev/null)"
  fi
fi
PKG_JSON="$NPM_PREFIX/lib/node_modules/$PKG/package.json"
BIN="$NPM_PREFIX/bin/claude"
[[ -n "$NATIVE" ]] && BIN="$(command -v claude)"   # ~/.local/bin/claude 링크. 래퍼가 고정해 둔 경로와 같다
STATE="${XDG_STATE_HOME:-$HOME/.local/state}/orca-baton"
LOCK="$STATE/claude-update.lock"
# 화면 문구: m "English" "한국어" (언어는 cc-baton 이 CC_BATON_LANG 으로 넘긴다)
m() { if [[ "$CC_BATON_LANG" == ko ]]; then printf '%s' "$2"; else printf '%s' "$1"; fi; }
R=$'\033[0m'; DIM=$'\033[2m'; BOLD=$'\033[1m'; GRN=$'\033[38;5;42m'; YEL=$'\033[38;5;208m'

[[ -n "$CC_NO_UPDATE" ]] && exit 0
FAILED="$STATE/update-failed"   # HUD 3행이 ⚠실패 로 띄운다
# npm 판도 네이티브 판도 아니면(Homebrew 등) 할 일이 없다. 여기서 안 멈추면 bin 을 40초 기다린다.
if [[ -z "$NATIVE" ]]; then
  command -v npm >/dev/null && command -v node >/dev/null && [[ -n "$NPM_PREFIX" ]] || exit 0
  [[ -e "$BIN" || -d "$LOCK" ]] || exit 0
fi
# 되살린 탭은 마우스 추적이 켜진 채일 수 있다. 여기서 기다리는 동안 마우스 신호가 글자로 쌓이지 않게 끈다(claude 가 뜨면 다시 켠다).
[[ -t 2 ]] && printf '\033[?1000l\033[?1002l\033[?1003l\033[?1006l' >&2

installed_version() {
  # 네이티브: 링크가 가리키는 파일 이름이 버전이다. 다른 탭이 바꿨을 수 있어 매번 다시 읽는다
  if [[ -n "$NATIVE" ]]; then basename "$(realpath "$BIN" 2>/dev/null)"; return 0; fi
  [[ -f "$PKG_JSON" ]] || return 0
  # node 를 띄우지 않고 읽는다. package.json 최상위 "version" 이 첫 번째로 나온다
  local v
  v="$(sed -n 's/^  "version": *"\([^"]*\)".*/\1/p' "$PKG_JSON" | head -n1)"
  # 모양이 달라 못 읽으면 node 로 (빈 값이면 매 실행 재설치로 이어진다)
  [[ -n "$v" ]] || v="$(PKG_JSON="$PKG_JSON" node -p "require(process.env.PKG_JSON).version" 2>/dev/null)"
  printf '%s' "$v"
}

# npm 이 bin 을 치워둔 순간을 넘긴다. 치운 건 길어야 설치 한 번 길이다.
wait_for_bin() {
  local i=0
  while (( i < 400 )); do          # 최대 40초
    [[ -x "$BIN" ]] && return 0
    sleep 0.1; (( i++ ))
  done
  return 1
}

lock_held=""
release_lock() { [[ -n "$lock_held" ]] && rm -rf "$LOCK"; lock_held=""; }
# 기다리지 않는다: 남이 설치 중이면 지금 claude 가 멀쩡하니(옆 폴더 설치) 바로 실패를 돌려준다.
acquire_lock() {
  local holder
  mkdir -p "$(dirname "$LOCK")" 2>/dev/null
  for _ in 1 2; do
    if mkdir "$LOCK" 2>/dev/null; then
      echo $$ > "$LOCK/pid" 2>/dev/null
      lock_held=1
      trap release_lock EXIT INT TERM
      return 0
    fi
    # 죽은 홀더가 남긴 락은 회수한다 (Ctrl-C·강제종료·재부팅). 재부팅 뒤엔 pid 가 남의 프로세스와 겹칠 수 있어 30분 넘은 락도 회수.
    holder="$(cat "$LOCK/pid" 2>/dev/null)"
    if [[ -n "$holder" ]] && kill -0 "$holder" 2>/dev/null && [[ -z "$(find "$LOCK" -maxdepth 0 -mmin +30 2>/dev/null)" ]]; then
      return 1
    fi
    rm -rf "$LOCK" 2>/dev/null
  done
  return 1
}

installed="$(installed_version)"

# 최신 버전은 30분에 한 번만 레지스트리에 묻는다. 매 실행·매 /swap 재기동마다 묻으면 0.5~1초씩 늦어진다.
CHECKED="$STATE/claude-latest"
latest=""
[[ -n "$(find "$CHECKED" -mmin -30 2>/dev/null)" ]] && latest="$(cat "$CHECKED" 2>/dev/null)"
if [[ -z "$latest" ]]; then
  # 레지스트리 조회는 5초 안에 못 받으면 포기(오프라인·VPN). 그냥 깔린 걸로 켠다.
  if [[ -n "$NATIVE" ]]; then
    latest="$(curl -fsS --max-time 5 "$NATIVE_DIST/latest" 2>/dev/null)"
    [[ "$latest" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || latest=""   # 오류 페이지를 버전으로 받지 않는다
  else
    latest="$(curl -fsS --max-time 5 "https://registry.npmjs.org/$PKG/latest" 2>/dev/null \
      | node -p "JSON.parse(require('fs').readFileSync(0,'utf8')).version" 2>/dev/null)"
  fi
  [[ -n "$latest" ]] && mkdir -p "$STATE" && printf '%s\n' "$latest" > "$CHECKED"
fi

if [[ -z "$latest" ]]; then
  echo "${DIM}[baton] $(m "couldn't check the latest version (network); running the installed ${installed:-?}" "최신 버전을 확인하지 못해(네트워크) 설치된 ${installed:-?} 로 실행합니다")${R}" >&2
  wait_for_bin || echo "${YEL}![baton] $(m "$BIN is missing; another tab may be installing" "$BIN 이 없습니다. 다른 탭에서 설치 중일 수 있습니다")${R}" >&2
  exit 0
fi

# 최신 == 설치본이면 조용히 통과. 설치본이 없거나 더 낮으면 갱신.
up_to_date() {
  local cur="$1"
  [[ -n "$cur" ]] || return 1
  [[ "$(printf '%s\n%s\n' "$cur" "$latest" | sort -V | tail -n1)" == "$cur" ]]
}

if up_to_date "$installed"; then
  rm -f "$FAILED"   # 이미 최신 — 예전 실패 표시는 낡은 것
  # 내가 설치할 일은 없다. 다만 다른 탭이 지금 reify 중일 수 있으니 bin 은 확인하고 넘긴다.
  wait_for_bin || echo "${YEL}![baton] $(m "$BIN is missing; another tab may be installing" "$BIN 이 없습니다. 다른 탭에서 설치 중일 수 있습니다")${R}" >&2
  exit 0
fi

if ! acquire_lock; then
  echo "${DIM}[baton] $(m "another tab is updating Claude Code; running the installed ${installed:-?}" "다른 탭이 Claude Code 를 업데이트 중이라 설치된 ${installed:-?} 로 실행합니다")${R}" >&2
  wait_for_bin || echo "${YEL}![baton] $(m "$BIN is missing" "$BIN 이 없습니다")${R}" >&2
  exit 0
fi

# 기다리는 동안 다른 탭이 이미 올려놨을 수 있다. 락 안에서 다시 본다.
installed="$(installed_version)"
if up_to_date "$installed"; then
  release_lock
  wait_for_bin || echo "${YEL}![baton] $(m "$BIN is missing" "$BIN 이 없습니다")${R}" >&2
  exit 0
fi

echo "${YEL}⬆${R} Claude Code ${installed:-$(m "(none)" "(없음)")} → ${BOLD}$latest${R} $(m "updating…" "업데이트 중…")" >&2
if [[ -n "$NATIVE" ]]; then
  # 끝났는지는 링크가 새 버전을 가리키는지로 본다(설치기 출력·종료 코드보다 확실하다)
  "$BIN" install "$latest" >/dev/null 2>&1
  if [[ "$(installed_version)" == "$latest" ]]; then
    echo "${GRN}✓${R} Claude Code $latest $(m "installed" "설치 완료")" >&2
    rm -f "$FAILED"
  else
    mkdir -p "$(dirname "$FAILED")" && touch "$FAILED"
    echo "${YEL}![baton] $(m "update failed; running the installed ${installed:-?}. By hand: claude install latest" "업데이트에 실패해 설치된 ${installed:-?} 로 실행합니다. 직접: claude install latest")${R}" >&2
  fi
  release_lock
  exit 0
fi
STAGE="$NPM_PREFIX/.baton-claude-stage"   # 같은 볼륨이라 mv 가 이름만 바꾼다
DST="$NPM_PREFIX/lib/node_modules/$PKG"
rm -rf "$STAGE"
if npm install -g --prefix "$STAGE" "$PKG@$latest" --no-fund --no-audit --loglevel=error >&2 \
  && "$STAGE/bin/claude" --version >/dev/null 2>&1 \
  && mkdir -p "$(dirname "$DST")" "$NPM_PREFIX/bin" \
  && { [[ ! -e "$DST" ]] || mv "$DST" "$STAGE/old"; } \
  && { mv "$STAGE/lib/node_modules/$PKG" "$DST" || { [[ -e "$STAGE/old" ]] && mv "$STAGE/old" "$DST"; false; }; } \
  && ln -sfn "$(readlink "$STAGE/bin/claude")" "$BIN.baton-new" && mv -f "$BIN.baton-new" "$BIN"; then
  echo "${GRN}✓${R} Claude Code $latest $(m "installed" "설치 완료")" >&2
  rm -f "$FAILED"
else
  mkdir -p "$(dirname "$FAILED")" && touch "$FAILED"
  echo "${YEL}![baton] $(m "update failed; running the installed ${installed:-?}. By hand: npm i -g $PKG@latest" "업데이트에 실패해 설치된 ${installed:-?} 로 실행합니다. 직접: npm i -g $PKG@latest")${R}" >&2
fi
rm -rf "$STAGE"   # 옛 버전도 여기 있다. 이미 떠 있는 claude 는 지워진 파일로도 계속 돈다
release_lock

# 여기서 bin 이 없으면 cswap 이 exec 단계에서 파이썬 트레이스백으로 죽는다. 먼저 알려준다.
if ! wait_for_bin; then
  echo "${YEL}![baton] $(m "$BIN has been missing for 40s; launching may fail." "$BIN 이 40초째 없습니다. 실행이 실패할 수 있습니다.")" >&2
  echo "   $(m "Fix by hand" "수동 복구"): npm i -g $PKG@latest${R}" >&2
fi
exit 0
