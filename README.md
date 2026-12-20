# trees

A local Markdown review application: render a Markdown document, select text,
leave comments, and have an OpenCode-backed agent answer in threads and edit
the document when asked. The first version follows `PLAN.md`.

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
- `--no-browser`: do not open the browser automatically.
- `--no-agent`: run the reader/comments/revisions without starting OpenCode.

The server binds to a random loopback port, sets a per-launch same-site token
cookie, and prints the URL. State lives in SQLite plus content-addressed
snapshots in the data directory; nothing is written into the document's
repository.

## Review flow

- Select rendered text (paragraphs, headings, list items, blockquotes, table
  cells, code blocks) and click **Comment**. Comments are queued FIFO per
  document and share one OpenCode session.
- The serial worker snapshots the document, re-resolves the thread's anchor,
  sends a prompt with a stable idempotent OpenCode message id, follows the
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

## Tests

```sh
go test ./...                 # unit, fake OpenCode backend, agent API/UI tests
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

## Layout

```text
cmd/trees/        flags, data directory, browser launch
internal/doc/        Markdown rendering, source map, sanitisation, assets
internal/anchor/     anchors, diff hunks, exact/fuzzy re-resolution
internal/session/    review sessions, queue worker, prompt, revisions
internal/opencode/   managed OpenCode server, HTTP adapter, events
internal/store/      SQLite migrations, queries, snapshot blobs
internal/server/     local HTTP API, SSE, auth, embedded UI
web/                 TypeScript UI, styles, embedded dist/
```
