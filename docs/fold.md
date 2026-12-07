# baton-fold: context folding (experimental)

`baton-fold` is a small local proxy between Claude Code and the Anthropic API. The model summarises
conversation ranges it has finished with; from the next request on, the proxy sends that summary in
place of the range. The client's own transcript is never changed, so a fold can always be undone.

It is a Go re-implementation of the core idea of
[billion-context](https://github.com/ranxianglei/billion-context) ("bili", MIT with an attribution
term, see [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md)). Only six things are implemented:
message numbers, the `compress` / `decompress` tools, a protected zone, a nudge, the in-proxy tool
loop, and the summary rules prompt. Everything else bili does is out of scope (see the last section).

References to bili below are `path:line` at commit `230753fc6`.

## Shape

```
Claude Code ──ANTHROPIC_BASE_URL──▶ baton-fold (127.0.0.1) ──▶ api.anthropic.com
                                        │
                                        └─ ~/.local/state/orca-baton/fold/<session id>.json
```

- A separate binary (`cmd/baton-fold`, logic in `internal/fold`). baton starts it or attaches to a
  running one when the chosen account has `"fold": true`, then adds only `ANTHROPIC_BASE_URL` to the
  environment of `claude`. If the proxy is not healthy baton prints a warning and starts `claude`
  without it.
- Listens on `127.0.0.1` only and refuses requests whose `Host` is not loopback.
- Only `POST /v1/messages` is ever rewritten. Every other path, and every request the proxy does not
  understand, is forwarded untouched. Authentication headers are passed through; the proxy does not
  read, store or log them.
- State is read from disk on every request and written with temp-file + rename. The process holds no
  session state, so restarting it loses nothing.

### Running it

baton does this for you (`baton set fold <account> on|observe`), but the proxy can also be run by hand:

```sh
baton-fold [--port N] [--upstream URL]
```

| | Default | |
|---|---|---|
| `--port`, or `BATON_FOLD_PORT` for baton | `48170` | `--port 0` picks a free port and prints it |
| `--upstream`, or `BATON_FOLD_UPSTREAM` | `https://api.anthropic.com` | where requests are forwarded |
| `BATON_FOLD_WINDOW` | from the request | context window in tokens, for the nudge |
| `BATON_FOLD_BIN` (read by baton) | next to `baton`, then `PATH` | which `baton-fold` baton starts |

`GET /__fold/health` answers `{"ok":true,"pid":…,"version":…}`. baton uses it to attach to a running
proxy, starts one (detached, output in `~/.local/state/orca-baton/fold/daemon.log`) when there is
none, and checks every five seconds while `claude` runs so a dead proxy comes back. One-shot calls
(`claude -p`, `--version`) are never routed through the proxy, and an `ANTHROPIC_BASE_URL` that is
already set is left alone. Alongside the address baton sets `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1`, which makes
Claude Code send its request-class header to a non-default base URL (bili sets the same,
`src/launcher.ts:1126`); the proxy uses it to recognise subagents.

### Observe mode

`baton set fold <account> observe` points that account's Claude Code at
`http://127.0.0.1:<port>/__fold/observe`. The proxy strips that prefix and forwards every request
and response byte for byte: no numbers, tags, tools, rules, nudge or folds, and a session folded
earlier goes out in full. It still runs the same sizing and nudge decision and writes the usage log
below, with `"mode":"observe"` and `"nudge":true` where a nudge would have been attached. Use it to
see real numbers before turning folding on. The mode travels in the address because one proxy
serves every tab.

### Usage log

Every upstream response of a streaming request with tools adds one line to
`<state dir>/<session id>.usage.jsonl` (mode `0600`). Fields that are zero are left out.

| Field | |
|---|---|
| `t`, `lane`, `model`, `mode` | time (UTC), conversation key, the request's model, `observe` when nothing was rewritten |
| `round` | 1 for the client's request, 2+ for the proxy's follow-ups in the same turn |
| `input`, `cache_read`, `cache_write`, `cache_write_1h`, `output` | the response's `usage`: uncached input, cache reads, cache writes (and the 1-hour part of them), output |
| `est`, `hidden`, `blocks`, `mass` | local estimates for the request sent: its size, what active folds kept out of it, how many folds applied, what could still be folded |
| `nudge` | a nudge was attached (observe mode: would have been) |
| `calls` | proxy tools run in this response, e.g. `compress`, `compress:failed`, `compress:noop`, `decompress` |
| `skip`, `agent` | a request passed through untouched and why (`subagent`); its usage is not known |

A fold shows up as a `compress` line, followed by a round whose `cache_write` is the price of the
changed prefix and later lines whose `cache_read` is smaller by about `hidden`. Nothing reads this
file yet; it is there to measure whether folding pays for itself.

## When a request is rewritten

A `POST /v1/messages` request is left byte-for-byte alone unless all of these hold:

1. it carries `x-claude-code-session-id` with a safe value (it becomes a file name);
2. the body is uncompressed JSON with a `messages` array and no `thread` object
   (server-side threads carry only deltas, so there is nothing to fold);
3. it has a non-empty `tools` array, or an existing fold of this session matches its messages;
4. it is not a subagent's request (below).

Rule 3 keeps tool-less side requests (titles, quota probes, classifiers) out: they get no numbers
and no tags. A tool-less request that does share history with a folded conversation still gets the
folded view, so it cannot overflow the window the main conversation fits in.

The tools, the rules prompt and the nudge are added only when the request streams
(`"stream": true`) and has tools, because the tool loop is implemented for SSE only. Other rewritten
requests get the view (numbers, tags, folds) and nothing else.

**Subagents.** Claude Code sends a subagent's requests under the parent's session id. They are
short-lived conversations, so the rules prompt and the tools would only add weight to each of their
requests: they pass through untouched and get no numbers. The test is bili's
(`src/session-id.ts:528-612`, checked there against live Claude Code 2.1.274 traffic):

- `x-claude-code-request-class: subagent` is a subagent, `main` is not;
- otherwise a request is a subagent's when it carries `x-claude-code-agent-id` or
  `x-claude-code-parent-agent-id` and no `system` block starts with `You are Claude Code` or
  `You are an interactive agent`. The header alone cannot decide: the main conversation carries the
  agent id from its second request on.

Each skipped request leaves a `"skip":"subagent"` line in the usage log. bili gives every subagent
its own compression lane instead; here they are simply not folded.

## Request transformation, in order

1. **Number** every message (`m00001`, …).
2. **Fold**: replace each matching active block's messages with one summary message.
3. **Tag** user-role messages with their number.
4. **Tools**: append `compress` and `decompress` to `tools`.
5. **Rules**: append the static rules prompt to `system`.
6. **Nudge**: when due, add one trailing user message. It exists in this request only.

Steps 1–5 are a pure function of the message contents and the session state, so the same history
always produces the same bytes. Untouched messages, tools and system blocks are copied as the raw
bytes the client sent; nothing is re-serialised. Top-level key order is preserved.

### 1. Message numbers

- One number per wire message, `m` + five digits, allocated in order of first appearance and never
  reused (bili `kernel/src/refs.ts:152-156`; the kernel principle "message ids are never reused",
  `docs/architecture/kernel.md`).
- A message is recognised across turns by a content hash: SHA-256 over the role and the content
  with `cache_control` removed, string content normalised to one text block, and
  `thinking` / `redacted_thinking` blocks left out. The nth repeat of the same hash in one request
  gets the suffix `_n`, as in bili (`kernel/src/wire/identity.ts:92-102`,
  `kernel/src/wire/message-id.ts:50-57`).
- The client resends the whole original history every turn, so numbering always runs on unfolded
  input and the same message always hashes the same.

### 2. Folding

A block (`b1`, `b2`, …) records the numbers of the messages it replaced, in order. It applies to a
request when its first and last numbers are found exactly `len(members) - 1` positions apart. A
block that does not match the incoming history (another conversation of the same session, or
history the client compacted itself) is simply not applied.

The summary takes the position of the first folded message, as one user-role message:

```
[Compressed conversation section b3: m00012–m00040] — <topic>
<summary>
```

bili renders `[Compressed conversation section] — topic` re-voiced as a user message
(`kernel/src/prune.ts:4`, `:566-578`, `kernel/src/wire/anthropic.ts:633-638`). The block id and the
range are added here so the model can always see what to pass to `decompress`.

A summary can never sit before the first user message or after the latest user question
(bili #2733 / #3640, `kernel/src/prune.ts:156-170`, `:495-516`): both messages are protected, a
summary is always placed where its range was, so it is always between them.

### 3. Tags

Every user-role message gets one extra trailing text block:

```
<fold-ref tokens="2.1K">m00012</fold-ref>
```

Assistant messages are numbered but never tagged or modified in any way. A range may still start or
end on one: `compress` resolves a number to the nearest message inside the range, and the nudge
lists exact endpoints.

bili tags text blocks of both roles (`kernel/src/render-refs.ts:59-77`, `:99-102`) and filters the
tags the model echoes back. Tagging only messages the model did not write avoids needing that filter
and guarantees thinking blocks are never touched (bili #1960).

### 4–5. Tools and rules

- The two tool definitions are appended after the client's tools (bili `src/server/inject.ts:82-94`).
  If the client already has a tool with one of these names the request is forwarded untouched.
- The rules prompt is appended to `system`: as a new last text block without `cache_control` when
  `system` is an array, joined with `\n\n---\n\n` when it is a string
  (bili `src/util.ts:716-726`). It is a constant, so the system prompt is byte-identical every turn.
- The prompt contains `COMPRESS_PHILOSOPHY` and `HOW_TO_COMPRESS_RULES` verbatim
  (bili `kernel/src/compression-rules.ts:32-75`) plus a short description of the tags and the tools.

### 6. Nudge

Shown when all of these hold for the conversation:

| Condition | Value | bili |
|---|---|---|
| context in use | ≥ 45% of the window, or ≥ 150,000 tokens if that is less | `nudge.minContextLimitPct`, `kernel/src/config.ts:11`; the 150,000 cap is not bili's |
| foldable candidates in total | ≥ 50,000 tokens | `growthFloor`/`growthCap`, `config.ts:16-17` |
| growth since the last nudge, if that nudge was not followed by a fold | ≥ 22,500 tokens (0.45 × 50,000) | `minGrowthRatio`, `config.ts:19`; `kernel/src/compress.ts:2341-2344` |

A successful `compress` clears the growth reference, so a remaining backlog of 50,000 tokens or more
is offered again on the next turn (bili `compress.ts:980-992`, first-sight bypass `:2408-2412`).
Only this "growth band" of bili's decision is implemented; its over-limit and emergency bands are not.

The nudge lists candidate ranges, oldest first, each with its token size, message count and
tool/text split (bili `kernel/src/nudge-text.ts:205-222`). It never states how full the window is:
"compress by need, not by percentage".

Candidates are runs of unprotected, unfolded messages. A run is cut at a user question (a user
message without tool results) once it holds 5,000 characters, the least `compress` accepts; a
smaller leftover joins the candidate before it (bili segments by turn and merges small ranges,
`kernel/src/segment.ts:34-49`, `kernel/src/recommend.ts:663-725`). No cut can separate a tool call
from its result. At most 30 are listed; the rest are summed in one line.

The size of the context is the last upstream `usage` of the conversation
(`input_tokens + cache_read_input_tokens + cache_creation_input_tokens`, bili `src/util.ts:205-226`)
plus the estimated growth since that request; without a usage report it is the local estimate
alone. Sizes printed per range and in tags are local estimates, bili's: one token per CJK
character, four other characters per token (`kernel/src/tokenize.ts:5-13`).

The window is 200,000 tokens unless the request carries an `anthropic-beta: context-Nm` header
(the first step of bili `src/server/handle.ts:1162-1169`). `BATON_FOLD_WINDOW` overrides both.

45% of a 1M window is 450,000 tokens, and until then every request re-reads that much, so the start
is capped at 150,000 tokens: a 200K window starts at 90,000 as before, a 1M window at 150,000.

The nudge is one trailing user message after the last conversation message (before a trailing
`system`-role run, bili `kernel/src/wire/anthropic.ts:506-514`). A request that ends with an
assistant message gets none, and neither do the proxy's follow-up requests. The client never sees
it, so it is never part of a later request (bili `src/server/prepare-anthropic.ts:644-650`).

## compress

Input is one string, as in bili (`kernel/src/compress-tools.ts:94-110`): one or more entries, each a
header line `m00150–m00220 optional topic` followed by that range's summary. A later line that
starts with a range overlapping an entry already read is summary text, not a new header: summaries
quote refs of their own range, and ranges in one call cannot overlap anyway.

For each entry:

1. **Resolve** the two numbers to positions in the incoming history. A number with no message in
   this conversation resolves inward to the nearest one that has.
2. **Widen** until no tool call is separated from its result (bili `kernel/src/tool-pairs.ts:54-91`)
   and any block the range touches is covered whole.
3. **Carve** the protected zone: protected messages at the head are skipped, and the range is cut at
   the first protected message after that (bili `kernel/src/unit-projection.ts:372-413`). Then
   narrow again until no tool pair is split. A range left empty is reported as "folded nothing",
   not as an error (bili `kernel/src/compress.ts:1839-1847`). When the cut shortened the range, the
   result names the protected message it was cut at, the range that is folded and the part after
   it that was left: system notices in the middle of the conversation are protected and carry no
   tag, so the model cannot see the cut coming.
4. **Record** a block. Blocks inside the range are consumed: the new block covers their messages and
   they become inactive (bili `kernel/src/compress.ts:2014-2040`).

The whole call is rejected, and nothing is folded, when an entry cannot be parsed, a summary is
shorter than 50 or longer than 20,000 characters, or the ranges together hold fewer than 5,000
characters (bili `kernel/src/config.ts:32-36`, `kernel/src/compress.ts:649`, `:2155-2189`,
`src/stream.ts:1586-1602`). A range whose summary is not smaller than what it replaces is skipped on
its own, with a note, and the other ranges of the call are still folded. Rejecting the whole call
there let one range, cut down to a fragment at a system notice, discard every other range of the
call, and the model, not knowing why, sent the same range again.

The original messages of every block are written to `<session id>.d/<block id>.json` next to the
state file, before the block is recorded.

### Protected zone

Never folded (bili `kernel/src/recommend.ts:73-76`, `:121-156`, `kernel/src/config.ts:41-42`):

- the first user message;
- the latest user question: the last user message without tool results, and the last user message
  with any text;
- the last 3 messages, and further back until 5,000 tokens are covered;
- messages whose role is neither `user` nor `assistant`, and the message right after one: the API
  wants a mid-conversation `system` message followed by an assistant message, and a fold starting
  there would put a user-role summary in its place (HTTP 400);
- the other half of any tool call or result that one of the above holds.

The `compress` call itself (bili `kernel/src/protected.ts:18`) needs no rule: the call and its
result exist only inside the proxy's loop and never have a number.

Thinking blocks are never edited. An assistant message is folded whole or not at all, together with
the results of its tool calls, so bili's turn-integrity invariants
(`kernel/src/turn-integrity.ts:172-176`) hold by construction.

## decompress

`decompress({"blockId": "b3"})` reads a block. The stored originals are rendered as text, one
`── mNNNNN [role]` line per message, and written to `<session id>.d/b3.txt`. Up to 10,000 characters
the text is also the tool result; a larger block answers with the file's path only, and the model
reads or searches the file with the client's own file tools. The block stays folded, so the request
prefix, and with it the prompt cache, does not change. This is bili's `decompress`: a stateless
read that spills large content to a file (`src/decompress-shared.ts:151-156`, `:247-284`, the
10,000-character limit at `:251`).

The path is on the first line of the result, so it is also in the marker line the client keeps
(`📤 [fold] Block b3 content — 12 message(s), ~8.4K tokens, saved to …/b3.txt`). That matters
because the tool result itself lives only inside the proxy's loop: it is gone from the next client
request, and it never reaches the model at all when the same response also called a client tool.

`decompress({"blockId": "b3", "restore": true})` marks the block inactive instead. From the next
request (including the next one in the same turn) the original messages are back in their place,
because the client has been sending them all along. This changes the prefix from the block on and
brings the block's full size back into every later request, so the tool description tells the model
to use it only when the whole range is needed again. A block that was consumed by a larger one
answers with the id of the block that now covers it; a block of another conversation of the same
session cannot be restored, only read.

## The tool loop

The proxy runs `compress` / `decompress` itself (bili `src/loop/core.ts:1415-1452`):

1. Upstream SSE is forwarded as it arrives. A `tool_use` block for one of the two tools is held back.
2. When that block ends, the tool runs and the client receives one text block instead, e.g.
   `📦 [fold] Compressed m00012–m00040 → 1 block(s), ~41.2K tokens saved.`
   (bili `buildVisibilityMarker`, `src/loop/core.ts:86-114`).
3. If the response stopped for tool use and held no other tool call, the proxy sends a follow-up
   request: the freshly folded view, plus the assistant message it just received (thinking blocks
   and signatures exactly as sent) and a `tool_result` for each call. The follow-up's output is
   appended to the same client response (bili `src/loop/core.ts:1690`, `:1801-1918`).
4. If the response also called a client tool, the client gets that call and no follow-up is made
   (bili `core.ts:1690-1712`).

At most 10 upstream responses are chained for one client request (bili `MAX_LOOP_ROUNDS`,
`src/loop/core.ts:53`); the tenth ends the turn with `end_turn`.

What the client receives is one valid Anthropic stream: a single `message_start`, content block
indexes renumbered without gaps, every block opened and closed, one `message_delta` and one
`message_stop`. The final `message_delta` carries the stop reason and the usage of the last upstream
response, including its input counts (bili `src/loop/adapter-anthropic.ts:230-262`); output tokens
of the earlier responses in the chain are not added up.

The `compress` call and its result never reach the client, so they are absent from every later
request. The status line stays in the client's transcript as ordinary assistant text.

Failures:

- First upstream response not `200` / not SSE: passed through as is.
- A follow-up request fails, or its response is cut off: the client stream ends with an SSE `error`
  event (the upstream error when there is one); a half-received event is dropped. Work already
  folded stays folded.
- A response the proxy cannot replay (unknown block or delta type) is not followed up; the turn ends.

## State

`~/.local/state/orca-baton/fold/<session id>.json` (honours `XDG_STATE_HOME`), mode `0600`:

```json
{
  "version": 1,
  "next": 124,
  "refs": {"9f2c…": 1, "9f2c…_1": 7},
  "nextBlock": 4,
  "blocks": [
    {"id": "b3", "members": [12, 13, 14], "topic": "…", "summary": "…",
     "tokens": 41200, "created": "2026-01-01T00:00:00Z", "active": true}
  ],
  "lanes": {"<hash of first message>": {"input": 91000, "est": 88000, "shown": 0}}
}
```

- `refs`: content hash → message number. `next` and `nextBlock` only grow.
- `blocks`: `members` are message numbers in order. Inactive blocks are kept.
- `lanes`: per conversation (keyed by the first message), the last upstream input size, the local
  estimate of that same request, and the size when a nudge was last shown.
- `<session id>.d/<block id>.json`: the original messages of a block, as the client sent them.
- `<session id>.d/<block id>.txt`: the same messages as readable text, written when `decompress`
  reads the block.
- `<session id>.usage.jsonl`: the usage log (see Running it).

Nothing here is ever deleted by the proxy.

The state is keyed by session id only. baton's `/swap` resumes the same session id on another
account, so numbers and blocks carry over.

## Cache

- Everything before a fold point is byte-identical from turn to turn: untouched parts are copied
  raw, and tags, summaries, tool definitions and the rules prompt are deterministic.
- The client's `cache_control` markers on messages that stay visible are never moved or removed,
  and the proxy adds none of its own. A marker inside a folded range goes away with the range;
  Claude Code puts its markers on the newest messages, which are protected.
- A tag is appended after the client's last block of a message, so a breakpoint on that block still
  ends the same cached prefix.
- A new fold changes the prefix from the fold point on, once. Everything after the fold point is
  written to the cache again: 50,000–75,000 tokens per fold in a real session of 80,000 tokens.
  A fold of a few thousand tokens costs more than it saves; fold large, old ranges, rarely. The
  proxy does not weigh this; the model decides.

## Known limits

- **The port is trusted.** baton treats whatever answers the health check on `127.0.0.1:<port>` as
  `baton-fold`, and Claude Code then sends its requests, with your login, to that port. Another
  local user who binds the port first would receive them. Do not turn fold on on a Mac you share
  with accounts you do not trust.
- **One proxy for every tab.** The first tab that needs the proxy starts it, with that shell's
  environment (`BATON_FOLD_UPSTREAM`, `BATON_FOLD_WINDOW`); later tabs attach to it as it is.
- **Repeated messages.** Two messages with identical content are told apart by their order
  (`_n`). If the client rewrites the earlier one, the later one takes over its number.
- **Chained responses count once.** The usage the client sees for a turn that folded is the last
  upstream response's, so the client's cost display undercounts output tokens for that turn.
- **Subagent test.** Without the request-class header (older Claude Code, or the hint variable not
  set), a main conversation whose system prompt does not start with one of the two known openings
  (a replaced system prompt) is taken for a subagent once it carries an agent id, and is then not
  folded. The usage log shows this as `"skip":"subagent"` lines and nothing else.
- **A read is not kept.** Text returned by `decompress` is in the context only until the turn hands
  control back to the client; after that only the marker line with the file path remains.
- **Compaction requests are not special-cased.** Claude Code's own summary request (request class
  `compaction`) without an agent id is handled as the main conversation, so it is folded and can
  carry a nudge.
- **Tested against the real API once** (Claude Code, one personal session, 2026-12-04): observe mode,
  `compress` with one and two ranges, a fold that swallows an older block, `decompress` read and
  `restore`, the nudge, and state surviving a proxy restart. Not seen on the real API: the subagent
  test (its headers are taken from bili's notes), compaction requests, and the loop limit.
- **Usage logs and `.txt` copies are never deleted.** They grow under the state directory until you
  remove them.

## Different from bili

| | bili | baton-fold |
|---|---|---|
| Unit | one item per content block | one per wire message |
| Tags | text blocks of both roles, echo filter on output | user-role messages only, no filter |
| Summary header | no id | block id and range |
| `decompress` | returns text, view stays folded; `toFile`, `full`, ranges | the same read, always with a file copy; `restore: true` unfolds the block |
| Originals | cached in the session store | one file per block |
| Nudge | carries the rules; pressure and emergency bands | lists ranges only; rules live in `system`; one band, gated at 45% of the window or 150,000 tokens |
| Subagents | a compression lane per subagent | passed through untouched |
| Usage | cache ledger, `acp_status` | one JSON line per upstream response; observe mode |
| Marker | stripped from replayed history | left in the transcript |
| Loop limit | ends with `max_tokens` | ends with `end_turn` |
| Tool calls | all held to the end of a round | only the two proxy tools are held |
| Non-streaming | has its own loop | view only, no tools |
| Server-side threads | declines the beta | passes the request through unfolded |
| Request bytes | re-serialised | untouched parts copied raw |
| Range line inside a summary | starts a new entry | summary text when it overlaps an earlier entry |

## Not implemented

Tier 2/3 distillation, `search_context`, `acp_status`, other API formats, MITM, auto-update, a web
panel, Codex support, per-subagent sessions, image restore, CCR/absorb, deleting old session state
(bili's session GC is opt-in and never deletes a session that was folded, `src/session-gc.ts`).
