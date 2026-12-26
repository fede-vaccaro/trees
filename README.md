# trees

A local Markdown review application: render a Markdown document, select text,
leave comments, and have an agent answer in threads and edit the document
when asked. Choose from OpenCode, pi, omp, claude, or Codex CLI. The first
version follows `PLAN.md`.

## Build

The UI is TypeScript and is compiled into `web/dist`, which is embedded in the
Go binary.

```sh
cd web && npm install && npm run build && cd ..
go build ./cmd/trees
```

## Run

```sh
./trees [flags] path/to/document.md
```

Flags:

- `--data-dir <dir>`: application data directory (defaults to
  `$XDG_DATA_HOME/trees`, `~/Library/Application Support/trees` on macOS,
  or `%AppData%\trees` on Windows).
- `--repo <dir>`: primary repository root (defaults to the enclosing git root
  or the document's directory). The document must live under this root.
- `--ref alias=path`: read-only reference repository, repeatable.
- `--agent <name>`: choose `opencode` (default), `pi`, `omp`, `claude`,
  or `codex`.
- `--no-browser`: do not open the browser automatically.
- `--no-agent`: run the reader/comments/revisions without starting an agent.

The server binds to a random loopback port, sets a per-launch same-site token
cookie, and prints the URL. State lives in SQLite plus content-addressed
snapshots in the data directory; nothing is written into the document's
repository.

### Codex CLI

Install Codex CLI and sign in with `codex login` or configure your usual
model provider. Then run

```sh
./trees --agent codex path/to/document.md
```

`codex-cli` is an alias for `codex`. Set `TREES_CODEX_BIN` to the executable
path if `codex` is outside your `PATH`.

trees uses `codex app-server` with isolated dynamic tools (tested with
Codex CLI 0.180.0). The CLI must confirm tool isolation before trees sends
a prompt. Codex can list directories and read files in the primary and
reference repositories. Its edit tool can only replace text in the reviewed
document. Shell commands and MCP tools are unavailable.

Comments and chat share a temporary Codex thread. After a restart, trees
restores up to 64 recent exchanges (64 KiB total) from its local database.
When you reply in an older thread, trees includes that thread’s history
if it fell outside the restored context.

## Review flow

- Select rendered text (paragraphs, headings, list items, blockquotes, table
  cells, code blocks) and click **Comment**. Comments are queued FIFO per
  document and share one agent session.
- The serial worker snapshots the document, re-resolves the thread's anchor,
  sends a prompt with a stable idempotent agent message id, follows the
  event stream (confirmed from stored messages), records the reply, and records
  a new revision plus diff if the document changed.
- Threads show queued/working/needs-attention/failed states. A stale anchor or a
  permission request parks the item until edited/re-anchored/retried, or the
  permission is allowed or rejected once.
- The revision control can view any revision's diff and restore it as a new
  revision.
- The Agent control in the top bar shows the session's model, reasoning effort,
  and context usage (used / maximum). Its panel lets you switch model/effort
  and compact the session. When compaction drops an earlier thread exchange
  from the active model context, the next reply in that thread automatically
  re-sends the thread's full prior conversation; subsequent replies rely on
  that restored prompt until another compaction.
- Switching `--agent` on an existing review resets the agent session and model
  settings while keeping threads, messages, and revisions. The new agent's
  first reply in each thread receives the stored conversation history.

## Tests

```sh
go test ./...                 # unit, fake backend, agent API/UI tests
go test -race ./...
```

The browser tests use the installed Chrome/Chromium (and skip if absent). The
opt-in real OpenCode smoke test starts the installed `opencode` server with an
isolated config/data directory and a fake local model:

```sh
TREES_OPENCODE_SPIKE=1 go test ./internal/session -run TestRealOpenCodeSpike -v
```

It verifies session resume, the config overlay (references, read-only sandbox,
single-document edit permission, denied out-of-scope reads), agent edits,
follow-ups sharing history, and restarting the managed server while idle.

The opt-in real pi/omp/claude/Codex tests use an isolated `HOME` and a fake local
model server:

```sh
TREES_PI_SPIKE=1 TREES_OMP_SPIKE=1 TREES_CLAUDE_SPIKE=1 TREES_CODEX_SPIKE=1 \
  go test ./internal/session -run TestRealAgentCLIs -v
```

Each verifies replies, shared history, document edits and revisions, reference
repository reads, out-of-scope read denial with no parked permission, and
session resume after a restart.

## Layout

```text
cmd/trees/        flags, data directory, browser launch
internal/doc/        Markdown rendering, source map, sanitisation, assets
internal/anchor/     anchors, diff hunks, exact/fuzzy re-resolution
internal/session/    review sessions, queue worker, prompt, revisions
internal/opencode/   managed OpenCode server, HTTP adapter, events
internal/agentproc/  shared JSONL agent subprocess plumbing
internal/piagent/    pi and omp JSONL RPC protocol and process adapter
internal/claudeagent/ claude stream-json protocol and process adapter
internal/codexagent/ Codex app-server client and scoped review tools
internal/store/      SQLite migrations, queries, snapshot blobs
internal/server/     local HTTP API, SSE, auth, embedded UI
web/                 TypeScript UI, styles, embedded dist/
```
