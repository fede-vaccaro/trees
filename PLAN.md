# Markdown review with an agent

A local application for reviewing a Markdown document the way one reviews a
Google Doc: highlight a passage, leave a comment, and have an agent answer it
in the thread and edit the document when the comment calls for a change.

This is the plan for the first version.

## Shape

One Go binary serves a local web UI and owns the document, comments, queue and
OpenCode integration. The UI is embedded in the binary and written in
TypeScript; the Go side owns everything that is not interaction.

- A **review session** is one Markdown document, its repositories, one
  OpenCode session and one FIFO queue.
- Different highlights use the **same OpenCode session**. All comments and
  follow-ups for the document share that conversation.
- The backend sends **one message at a time** per review session. A session
  worker takes the oldest queued comment, sends it, records the reply and any
  document edit, then takes the next.
- The agent reads and edits the document at its real path. There are no
  worktrees, draft branches or parallel agent runs.
- The application records a snapshot of the document before and after every
  run, so an agent edit can be shown, inspected and undone. It does not commit
  to Git.

Opening a different document starts a different review session. Reopening a
document returns to its existing session.

## Scope

In scope:

- Correct rendering of CommonMark/GFM documents with an outline and local
  images and links.
- Selecting rendered text, commenting on it, and seeing highlights and comment
  threads that survive edits and restarts.
- A serialized agent conversation per document, backed by OpenCode.
- Agent replies in threads, agent edits to the document, revision history,
  diff and undo.
- One primary repository plus any number of read-only reference repositories.

Not in scope for the first version:

- Typing directly in the rendered document. Changes enter through comments or
  an external editor. Direct editing needs its own writer and conflict rules.
- Other human commenters. A thread has the user and the agent.
- An OpenCode session per thread, parallel document edits, streams, merges or
  Git integration.
- Vector embeddings or retrieval. "Embedding" here means putting the document
  path, highlighted text and context into the prompt.

## Session, threads and queue

A review session has one document and one worker. The document is identified
by its canonical absolute path. A session also stores the primary repository
root and the reference repositories; the document must live under the primary
root. Changing the repository list affects later runs.

A comment creates a queue item and a thread card. A reply in an existing
thread creates another queue item against that thread. Threads group the
conversation in the UI; they do not have separate agent sessions.

Queue item states:

```text
queued -> resolving -> running -> done
                            |-> needs_attention
                            |-> failed
```

- `resolving` means the stored highlight is being located in the current
  document before the message is sent.
- `needs_attention` means the highlighted text can no longer be identified or
  the agent is blocked by a permission. The item is not sent with stale
  context; the user can edit the comment or anchor it again and retry.
- `failed` records an OpenCode or transport error. It stays in the thread with
  a retry action. There are no automatic retries of a completed prompt.

Only one item per session may be in `resolving`, `running` or the completion
step.

## Message sent to the agent

When an item is sent, the worker takes the highlight and context from the
document as it is at that moment, then builds:

```text
Document: /abs/path/to/doc.md
Highlighted: the id is the first letter of the name
Context: [...] to store the user in the database, the id is the first letter of the name from the user credentials [...]
Comment: Use the full name instead.

Reply in this session. Edit the document only if the comment calls for a change.
```

`Highlighted` is the selected source text. `Context` is the highlighted text
with a short run of the preceding and following source text, enough to locate
it in its sentence. `Comment` is the user's message. On a follow-up, it is the
new reply in that thread.

The agent is configured once with its standing instructions:

- It is reviewing this document and may read the primary repository and all
  listed reference repositories.
- It always replies in the OpenCode session. The application appends that
  reply to the thread that sent the message.
- It may edit only the document named in `Document`, and only when the
  comment calls for a change. It preserves the document's Markdown style and
  changes only what the comment requires.
- It does not need to repeat the whole document in its answer. The file is
  available at `Document` and the session contains earlier exchanges.

The prompt builder is one function with tests. The session history is not
re-sent by the application; OpenCode owns the session transcript.

## The serial worker

Each review session runs one worker goroutine, which is also the queue. On
startup it loads unfinished items and continues from the oldest.

For each item:

1. **Snapshot.** Record the current document contents as the base revision if
   it differs from the last known revision. This covers changes made outside
   the application.
2. **Resolve the anchor.** Locate the thread's highlight in the base revision
   using the anchor rules below. If it cannot be identified unambiguously,
   mark the item `needs_attention` and stop.
3. **Build and record the message.** Build the text above with current
   context. Give the OpenCode message a stable ID derived from the queue item,
   and persist the item as `running` before making the request.
4. **Send once.** Submit the prompt to the session. OpenCode's create-message
   ID is idempotent, so resending the same item after an uncertain failure
   returns the original message rather than adding a second one.
5. **Follow completion.** Use the OpenCode event stream for liveness and
   completion. Completion is confirmed from the stored session messages, not
   from the event alone.
6. **Collect the result.** Append the agent's final text to the thread. Read
   the document again. If it changed, store a new revision attributed to this
   run, compute the diff against the base revision, attach it to the thread,
   and re-anchor every thread against the new revision.
7. **Continue.** Mark the item `done` and take the next item.

While an item is `running`, file changes are not fed to anchor resolution.
They are collected into the post-run snapshot. External edits made during a
run are therefore part of that snapshot; the first version does not try to
separate them from the agent's edits.

On restart, an item left in `running` is reconciled with OpenCode before any
new prompt is sent: fetch the session messages around its stable message ID.
If the agent has answered, finish the item normally. If it is still running,
resume following it. If the server no longer has it, mark the item `failed`
with a retry action.

If the document is unchanged after a run, no revision is created and no
document highlight changes.

## Document rendering and source positions

Markdown is parsed and rendered on the server with Goldmark: CommonMark and
GFM, footnotes, definition lists, syntax highlighting for fenced code, and
heading anchors. Raw HTML is passed through a strict allowlist or rendered as
text; it is never injected as authored. Local images and links are served
through a document asset endpoint restricted to the session's repositories.
Nothing outside those roots is readable through it.

Rendering also produces a source map. Every selectable block and text leaf
records its UTF-8 byte range in the Markdown source. Generated text such as
list markers and table punctuation is not selectable. All offsets in the
backend are source bytes; conversion to browser string offsets happens in one
place in the client.

The HTML and map are cached by document content hash. A selection in the
browser is resolved through the map to a source range, not to a DOM node.
Highlights are drawn over the rendered document from source ranges and do not
modify the HTML or the Markdown file.

Supported selections are text inside a paragraph, heading, list item,
blockquote, table cell or code block. A selection that crosses non-text
structure is normalised to the containing blocks.

## Comment anchors

An anchor stores everything needed to find the same passage again:

- source byte range in the revision where it was made;
- the quoted source text;
- a short prefix and suffix from the source;
- the heading path and block position at the time;
- the revision it was last resolved against.

The byte range is useful in the current revision and never trusted across
edits.

When a revision changes, each thread's anchor is resolved in this order:

1. **The edit made for this thread.** For the thread whose run produced the
   new revision, map its old range through the diff hunks. If the old range
   overlaps changed text, the thread follows the resulting changed range,
   even when the wording is entirely new. If it does not overlap a change, the
   thread stayed on unchanged text and moves with it.
2. **Exact quote.** Search the current source for the exact quote, first
   under the same heading path, then in the document. Use it if there is one
   match, or if context and position choose one match unambiguously.
3. **Normalised or fuzzy match.** Compare whitespace-normalised text and
   nearby context, constrained to the expected section where possible.
   Accept only a result above a similarity threshold with a clear margin over
   the next candidate.
4. **Needs attention.** Otherwise keep the old quote and mark the thread
   unanchored. It stays in the comment rail with its quoted text and can be
   reattached by the user or by replying with a new selection.

A thread is never silently attached to an ambiguous passage.

The same resolver runs before a queued item is sent. A comment made before an
earlier agent edit may point at text that has since changed; it is resolved
against the current document and sent with current context, or parked as
`needs_attention`.

## OpenCode integration

The first backend uses OpenCode's local HTTP API rather than driving its CLI
and parsing terminal output. The adapter needs sessions, prompt submission with
a caller-supplied message ID, session messages, events, interruption and
permission handling.

The application starts a managed OpenCode server for an active review session
with an app-generated configuration overlay. That gives each session its own
references and agent permissions without editing files in the user's
repository or global OpenCode configuration. Normal provider and model
configuration is still loaded from the user's OpenCode setup. The server may
be stopped when a session is idle; the stored OpenCode session ID is resumed
when work starts again. A small spike must confirm session resume and config
overlay behaviour on the installed OpenCode version before this is built on.

References are the other repositories in the session, by absolute path and
alias. The agent configuration for the review session allows:

- reads, globs, greps and reference access in the primary repository and
  reference repositories;
- edits to the one document path only;
- no shell, and no edits elsewhere.

Out-of-scope actions are denied rather than popping a permission dialog in the
middle of a document review. If an agent still reaches a permission request,
the queue item is parked as `needs_attention` with the request shown in its
thread. It is resumed only after the user allows or rejects it once.

The event stream drives progress indicators and wakes the worker when a run
ends. It is treated as lossy: stored messages and document contents are the
source of truth, and reconnecting or restarting reconciles from them.

A CLI backend using `opencode run --format json` can implement the same
backend interface later. It is not needed for the first version; streaming
and permission behaviour are weaker through the CLI.

## Persistence

Storage is a SQLite database in the application data directory, with document
snapshots in content-addressed files next to it. A pure-Go SQLite driver keeps
the binary self-contained. No application metadata is written into the
document repository.

Initial tables:

- `sessions`: id, canonical document path, primary repository root, OpenCode
  session id, timestamps.
- `repos`: session, canonical path, alias.
- `threads`: session, status, anchor JSON, last resolved revision, timestamps.
- `messages`: thread, author (`user` or `agent`), body, queue item, revision,
  timestamp.
- `queue_items`: session, thread, comment, state, base revision, result
  revision, stable OpenCode message id, error, timestamps.
- `revisions`: session, parent, content hash, source (`external`, `agent`),
  producing queue item, timestamp.

Snapshots are stored by SHA-256 of their bytes. Schema migrations are embedded
and applied at startup. Writes that change queue state, messages and revisions
use transactions. The database uses WAL mode and a busy timeout.

The application data directory follows the platform convention
(`$XDG_DATA_HOME/trees` on Linux, Application Support on macOS, AppData on
Windows) and can be overridden by a flag.

## Local server and UI

The Go server binds to loopback on a random port for each launch. A per-launch
token in a same-site cookie protects mutating requests and the event stream.
The browser is opened automatically unless disabled. The server exposes JSON
resources for sessions, document views, threads, comments, revisions and
queue items, plus one server-sent-events stream for changes.

The main screen is the rendered document with a comment rail on the right and
a collapsible outline on the left.

- Selecting text shows a small **Comment** action. Submitting creates a
  thread and queues a message.
- Threads show the user's comment, agent replies and a card for a document
  edit with a summary and a link to the diff. A thread shows when it is
  queued, being worked on, needs attention, or failed.
- Highlights have a per-thread colour. Clicking one focuses its thread;
  clicking a thread scrolls to its highlight. Unanchored threads remain in
  the rail with their quote.
- A revision control shows what the agent changed. Any revision can be viewed
  as a diff and restored, which writes the old contents back as a new
  revision. The OpenCode session is not rewritten; the agent sees the restored
  file on its next run.

There is no stream picker, branch view or separate jobs page.

## Code layout

```text
cmd/trees/             flags, data directory, browser launch
internal/doc/             Markdown rendering, source map, selection model
internal/anchor/          anchor creation, diff mapping, re-resolution
internal/session/         review session, queue worker, prompt building
internal/opencode/        managed server and HTTP adapter
internal/store/           SQLite schema, queries, snapshot blobs
internal/server/          local HTTP API, SSE, embedded UI
web/                      TypeScript UI and styles
```

`doc`, `anchor` and `session` are independent of HTTP and OpenCode so their
rules can be tested without a browser or a model.

## Delivery

### 1. Reader

Open a document with its primary repository, render it correctly, navigate
the outline, show local images and links, and reload when the file changes.
Build the source map and verify that browser selections resolve to the right
source ranges.

Done when a GFM document with tables, code, nested lists, links and images
renders correctly and selections report exact source spans.

### 2. Comments, threads and anchors

Add the comment rail, highlights, threads, replies, resolve/reopen, and
storage. Re-resolve anchors after external edits. No agent yet.

Done when comments survive restarts and keep pointing at the right text after
insertions, rewrites, moves and deletions, with ambiguous cases parked.

### 3. Agent answers through one session

Add the managed OpenCode server, the per-session worker, the prompt shape,
message submission, event handling, reply capture, restart reconciliation and
reference repositories. The agent is read-only at this stage.

Done when comments on several passages receive answers in order through one
OpenCode session, follow-ups continue that session, and restarting the
application neither loses nor duplicates a question.

### 4. Agent edits

Allow the document edit permission, detect file changes after a run, store
revisions and diffs, show the edit in its thread, and add undo. Finish the
interaction between edits and pending anchors, and anchor mapping for the
thread whose edit caused the change.

Done when a comment causes an edit, a later queued comment sees the edited
document, and reverting any revision leaves the document and all threads in a
consistent state.

### 5. Hardening

Cover external edits during runs, OpenCode server loss and resume, permission
parks, failed-item retry, large documents, Unicode selections and paths with
spaces. Add the optional CLI backend only after the HTTP path is complete.

## Tests

- **Rendering:** CommonMark/GFM fixtures compared with expected HTML, plus
  source-map assertions for every selectable block type; sanitisation cases.
- **Anchors:** table-driven edits for insertion before a quote, rewriting the
  target, moving a section, duplicating a quote, deleting it, and edit-through
  mapping for the thread that caused a change.
- **Queue:** one active item per session, ordering, follow-ups, stale anchors
  before dispatch, idempotent resend, completion, failure and restart states.
- **OpenCode adapter:** a fake HTTP server that runs prompts, streams events,
  loses connections, completes while the app is down and edits files. A small
  opt-in smoke test runs against a real local OpenCode setup.
- **Storage:** migrations, snapshot deduplication, transactional queue
  transitions and recovery from an interrupted run.
- **UI:** selection-to-source mapping for formatted text, tables and code;
  highlight movement after edits; commenting and thread navigation in a
  browser test.
