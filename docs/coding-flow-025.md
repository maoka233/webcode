# Mac coding flow — 0.2.5-dev

## Scope

This release improves four existing paths: response waiting, compact context,
batch reads/edits, and bounded workspace admission waiting. It keeps the same
13 MCP tool names, durable job/work identity, SHA preconditions, and Peekaboo
backend. It does not add PTY, classify arbitrary shell commands as read-only,
remove workspace writer exclusivity, or change OAuth/tunnel/desktop permissions.

## Waiting without repeated empty polling

`exec.wait_ms` remains a response budget, not command lifetime. It defaults to
1000 ms and permits up to 15000 ms. `wait_mode=auto` or `completion` coalesces
noninteractive output until completion, the response deadline, or a bounded log
page is ready. `data` returns on first new output. Interactive jobs always return
new prompt output promptly, including when completion mode is requested.

`job_read` defaults to the same noninteractive completion behavior when a wait
budget is provided. Zero wait still returns immediately. `next_action` normally
suggests a 10000 ms completion wait for noninteractive jobs and a 1000 ms data
wait for interactive jobs. Unread pages are drained without a wait. Byte cursors
remain caller-owned. Response wait/mode and admission budget are excluded from
execution identity: changing them on a same-operation retry never starts another
command. Request cancellation still does not kill an already launched runner.

## Compact context with explicit recovery

`context` defaults to three recent/active jobs matching its work query, with
active jobs first and explicit truncation. `detail=full` expands to 30. Unlike
the prior implementation, project filtering also applies to the attached jobs.

`workspace_open` defaults to the current rules, Git state, one latest checkpoint,
and server-observed recovery (including old unfinished jobs and the latest
finished job's log tail). It omits the redundant 20-job history and recent intent
list. `detail=full` exposes the previous history; the compact result carries an
explicit expansion request. Public `Baseline` internals retain their full view.

Applicable AGENTS.md rules now include a SHA256. A caller may pass `known_rules`,
a map from a received absolute rule path to its received hash, to workspace_open,
read or search. Only exact, nontruncated matches omit content and return
`unchanged=true`. Changed rules always return their content. A new caller that
does not supply hashes gets the text again: the server never assumes that an
older conversation's context is still available. Truncated rules are not elided.

## Batch file operations without new tool names

`read` accepts either one `path`, or 1–16 `files` entries containing path and
optional start_line/max_lines/max_bytes. Top-level max_bytes bounds the sum of
returned text (default 64 KiB, maximum 256 KiB), not the JSON/rule metadata.
Applicable rules are deduplicated once per batch. Missing files have per-file
errors; truncated ranges and unprocessed entries are explicit. Cross-file reads
are not an atomic snapshot; per-file hashes supply edit preconditions. Images
continue to use the single-path request.

`edit` accepts the original path/expected_sha256/old/new shape, or `files` with
path, expected_sha256, and an `edits` array of old/new/expected_matches entries.
There may be at most 16 files, 128 replacements, and 1 MiB of replacement text.
Edits within a file apply in listed order. Original and prepared file contents
are bounded to 16 MiB total. New file creation remains in write; this release
extends the existing exact-text implementation rather than inventing another
unified-diff parser.

Every file and replacement is prechecked before the first write. Each file
replacement remains atomic and rechecks the expected hash immediately before
replacement. This is NOT a filesystem-wide atomic transaction. A late failure
returns `partial_or_unknown`, the confirmed applied files, and the uncertain
path; no automatic rollback writes over concurrent changes. A process crash
leaves the existing pending intent non-replayable. Completed same-ID retries
return the saved result. Single-file deletion fingerprints preserve v0.2.4's
JSON field presence/order, so an upgrade does not turn an old retry into a new
edit or spurious conflict.

## Short contention waits

`exec`, `write`, and `edit` accept `lease_wait_ms`: omitted means 1000, zero is
immediate, maximum is 5000. The server waits only after a workspace_busy refusal
explicitly states that the requested operation did not start. It retries lease
admission, never a command or uncertain write. Cancellation before admission
creates no file/job/intent. A timeout returns the original blocker and elapsed
wait; it does not leave queued background work.

This is bounded admission waiting, not a persistent FIFO. Long-lived servers
still need a separate work strategy; arbitrary exec continues to acquire an
exclusive workspace writer lease. Native read/search remain usable while a
command holds that lease. Unknown or stale jobs do not have their lease stolen.
