<div align="center">

<img src="docs/assets/logo.svg" alt="" width="96" />

# orca-baton

**Start Claude Code on the right account, and move a conversation between your accounts, full transcript included.**

[![CI](https://github.com/juunghyun/orca-baton/actions/workflows/ci.yml/badge.svg)](https://github.com/juunghyun/orca-baton/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-8250DF?style=flat-square)](LICENSE)
[![macOS](https://img.shields.io/badge/platform-macOS-57606A?style=flat-square&logo=apple)](#install)

English | [한국어](README.ko.md)

</div>

Your team seat and your personal plan are separate Claude accounts. `baton` starts Claude Code on the account that owns the folder you're in, keeps each account's conversations and memory apart, and when a task moves, `/swap personal` continues the same conversation on your other account in the same tab. A statusline HUD shows which account you're on and how much is left on each.

It's built for [Orca](https://github.com/stablyai/orca) (point Orca's Claude command at `baton claude`) and works the same in a plain terminal.

> **Successor to [cc-baton](https://github.com/juunghyun/cc-baton)** (Python, built on claude-swap). orca-baton is a single Go binary, each account folder keeps its own login, and it never stores or reads tokens. See [Moving from cc-baton](#moving-from-cc-baton).

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/juunghyun/orca-baton/main/scripts/install.sh | sh
```

This puts `baton` in `~/.local/bin`, checks the download's checksum, and runs `baton install`, which adds `/swap`, its hook and the HUD to `~/.claude/settings.json` and makes the Orca link `~/.local/share/orca-baton/bin/claude`. It never asks anything, is safe to re-run, backs up `settings.json` first, stops if that file isn't valid JSON, and leaves a statusline you already have alone.

Then tell baton about your accounts and folders:

```sh
baton add work --dir ~/.claude --group work   # the login you already have
baton add personal --group personal           # new folder; Claude Code opens there, run /login once
baton rule add ~/personal personal            # folders under ~/personal use personal
baton rule default work                       # everything else uses work
```

**Orca:** in Orca's settings (Agents → Claude → command), set the Claude command to `~/.local/share/orca-baton/bin/claude` (full path). It's a link to baton named `claude`; Orca only adds its own plugin after a command with that name. Keep that folder out of your PATH. If you passed account-specific flags to Claude in Orca (such as `--settings` or `--mcp-config`), move them to that account's `args` in baton's config and clear them in Orca. baton doesn't change Orca's settings.

**Plain terminal:** run `baton` instead of `claude`. Arguments go to Claude Code as they are (`baton --resume`, `baton -c`, …).

## Which account starts

1. `--resume <id>`: the account that has that conversation (the most recently used copy if several do).
2. A git worktree (including Orca's worktree workspaces): the rule for its original repository's path.
3. Otherwise the longest matching folder rule.
4. No rule matches: the default account.

`baton <account> [args…]` overrides all of that. If you resume a conversation that only exists on another account, it's copied over first.

## Moving a conversation

Type `/swap personal` in Claude Code. The hook handles it before any model call (so it works even when the account has hit its limit), Claude Code exits, the transcript and its tool outputs are copied to the other account, and the same conversation resumes there in the same tab. The original copy stays where it was; your other conversations and prompt history stay with their accounts.

Moving to an account in another group (work ↔ personal) asks first; `/swap personal --yes` goes ahead. `/swap` alone lists your accounts.

## HUD

Three lines under the prompt:

1. The account and its group, with this account's 5-hour and weekly usage and time to reset.
2. Your other accounts' usage. Each session writes its own account's numbers to a small file that the others read, so no network calls and no tokens. Old numbers show their age; a window past its reset time shows as reset.
3. Model, effort, context use and the switches you turned on.

## Commands

| Command | What it does |
|---|---|
| `baton [args…]` / `baton claude [args…]` | Start Claude Code on the account the rules pick |
| `baton <account> [args…]` | Start on that account |
| `/swap <account> [--yes]` | Move this conversation to another account, in the same tab |
| `baton add <name> [--dir D] [--group G] [--color C]` | Add an account (a new folder under `~/.claude-accounts` unless `--dir`) |
| `baton list` · `rm <name>` · `alias <name> <new>` | List, remove (the folder stays), rename |
| `baton rule [add <path> <account> \| rm <path> \| default <account>]` | Folder rules |
| `baton set bypass\|update\|chip on\|off` | Skip permission prompts · keep npm-installed Claude Code updated · effort level chip |
| `baton set fold <account> on\|off\|observe` | Context folding for that account (experimental, off by default; see below) |
| `baton lang en\|ko` | Display language |
| `baton install` · `uninstall` | Add or remove `/swap`, its hook and the HUD |

Settings live in `~/.config/orca-baton/config.json`. Per-account `args` and `env` are added only when that account starts:

```json
{
  "accounts": [
    {"name": "work", "dir": "~/.claude", "group": "work", "args": ["--mcp-config=/Users/me/.claude/work-mcp.json"]},
    {"name": "personal", "dir": "~/.claude-accounts/personal", "group": "personal", "color": "39"}
  ],
  "rules": [{"path": "~/personal", "account": "personal"}],
  "default": "work"
}
```

## Context folding (experimental)

Off by default. When you turn it on for an account, that account's Claude Code talks to the API through `baton-fold`, a small proxy on `127.0.0.1`. It lets the model fold parts of a long conversation it no longer needs into summaries it writes itself, and unfold them again later. Your transcript on disk is not changed; folding only changes what is sent to the API.

`baton-fold` is a separate program and releases don't ship it yet. Build it from a clone, next to `baton`:

```sh
go build -o ~/.local/bin/baton-fold ./cmd/baton-fold
```

Turn it on or off per account. It applies to Claude Code tabs opened afterwards:

```sh
baton set fold personal observe   # change nothing, only record token usage
baton set fold personal on
baton set fold personal off
```

- With fold on, baton starts `baton-fold` if it isn't running and sets `ANTHROPIC_BASE_URL` for that Claude Code only. If the proxy can't start, baton says so and starts Claude Code without it. One-shot calls (`-p`, `--version`) never use it.
- The model gets two extra tools, `compress` and `decompress`. When one runs you see a line such as `📦 [fold] Compressed m00012–m00040 → 1 block(s), ~18.2K tokens saved.`
- Folds are kept per session in `~/.local/state/orca-baton/fold/`, together with the original messages, so they survive `/swap` to another account that has fold on. Delete that folder to forget every fold; the next request then goes out in full.
- `observe` sends Claude Code through the proxy without changing anything. Both `observe` and `on` write one line of token usage per request to `~/.local/state/orca-baton/fold/<session id>.usage.jsonl`, so you can see what folding would cost and save before you turn it on.
- Your login passes through the proxy untouched and is never stored or logged. The proxy listens on `127.0.0.1` only (port 48170; `BATON_FOLD_PORT` changes it).
- To stop the proxy, turn fold off, reopen the tabs that used it, then `pkill -x baton-fold`. A tab that still has fold on brings the proxy back within a few seconds.

How it works and what is not implemented: [docs/fold.md](docs/fold.md).

Context folding uses [billion-context](https://github.com/ranxianglei/billion-context) and its kernel [acp-kernel](https://github.com/ranxianglei/acp-kernel): `baton-fold` re-implements their core design in Go and carries their summary rules and tool descriptions (MIT with an attribution term, see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)).

## Uninstall

```sh
baton uninstall && rm ~/.local/bin/baton
```

Removes only what baton added to `settings.json`. Accounts, rules and account folders stay. Point Orca's Claude command back to `claude`.

## Moving from cc-baton

1. `cc-baton uninstall`: stops claude-swap from touching your logins. `~/.claude-swap-backup` stays.
2. Install orca-baton as above, then `baton import`: registers your claude-swap accounts with their folders, groups and colors, and your language and switch settings. Nothing is copied or converted.
3. Add folder rules (`baton rule add …`).
4. If an account asks you to log in, run `/login` once in that account's Claude Code.

Not carried over from cc-baton: the account picker (folder rules pick the account), automatic swap on rate limits (swap by hand with `/swap`), idle-session sleep, MCP server copying, and the usage API.

## Before you use it

- **Your own accounts only.** Sharing an account or its login with anyone else is not allowed under Anthropic's [Consumer Terms](https://www.anthropic.com/legal/consumer-terms).
- **Each account keeps its own limits.** baton only changes which of your accounts Claude Code uses; it doesn't raise or reset any limit.
- **Work conversations belong to your organization.** Team and Enterprise seats are covered by your organization's agreement ([Commercial Terms](https://www.anthropic.com/legal/commercial-terms)), under which the organization owns its inputs and outputs. After a move to a personal account, the conversation is handled under the [Consumer Terms](https://www.anthropic.com/legal/consumer-terms), including use for model training unless you opt out. The group check asks before such a move.
- **Permission prompts stay on unless you turn them off.** `baton set bypass on` starts Claude Code with `--dangerously-skip-permissions`, which lets Claude run commands without asking. It's off by default.
- baton reads parts of Claude Code that aren't official APIs (the session registry and the statusline input). Built against Claude Code 2.1.329 on macOS.

## Development

```sh
go vet ./... && go test ./...
```

Tests run the real binary against a temporary home folder and a fake `claude`, so they never touch your accounts.

## Author's note

I work across a team seat and a personal plan every day. Every time a task moved from one account to the other, the conversation stayed behind and I had to explain everything again. baton is the smallest thing I could build that keeps the thread.

orca-baton is an unofficial add-on, not affiliated with or endorsed by Anthropic or Orca. Claude and Claude Code are trademarks of Anthropic, PBC. MIT licensed; provided as is, without warranty.
