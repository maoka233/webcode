# Coding recovery and execution evidence — 0.2.6-dev

## Scope

This release keeps the same 13 MCP tool names, input schemas, safety annotations,
workspace identity, SHA preconditions and operation fingerprints. It does not add
an agent scheduler, merge execution channels, disguise shell commands as reads,
or change OAuth, tunnels, desktop backend configuration or client permissions.

The improvement is evidence recovery when the current client cannot submit new
writes, not a claim that a server can fix or observe ChatGPT's internal tool
selection, hidden agents, permissions or response delivery.

## Read-only recovery using existing arguments

The existing `context.query` accepts these explicit selectors:

```text
work:<work_id>
work:<work_id> before:<operation_id>
operation:<operation_id>
job:<job_id>
```

Ordinary project/path substring queries retain their behavior. The reserved
selectors are documented query syntax, not hidden execution in a read tool.
They only inspect existing work state, rules, Git metadata, operation results,
job state and log tails. They create no work, operation, job, trace or lease.
`workspace_open` remains available for creation and backward-compatible resume;
read-only recovery no longer depends on its write annotation.

A work response includes an `operations` page with eight receipts by default,
or twenty with `detail=full`. Receipts retain file paths/hashes, recorded errors,
partial result data and references to actual jobs. This avoids relying only on
the latest shell command, which may be an unrelated status query. Oversized or
malformed saved results are explicitly omitted/unknown, never promoted to
success. Each recorded result is bounded to 8 KiB of returned JSON.

`operations.next_action` uses the same existing context parameters. Follow it
verbatim to read older records in `(created_at_ms DESC, operation_id DESC)` order.
The cursor belongs to the reader and is checked against its selected work. New
operations do not shift already-issued older-page boundaries. Results are live,
not an atomic snapshot. Re-reading a page never consumes another reader's result.
Job log byte cursors remain independently owned by each reader as before.

At a gateway, `work:` uses the original full pinned `rn1:` handle. Continuations
and nested receipts preserve that handle. Operation/job lookup requires an
explicit node ID instead of broadcasting a possibly ambiguous operation ID.

## Request / operation / job correlation

Every reached tool handler returns a `trace` with the current request ID, tool
and available work/operation/job identifiers. Begin/end logs use the same IDs.
Only identity fields are added to these logs, not command text, file content,
stdin, credentials or desktop input.

New coding-operation admission persists its original request ID transactionally
with the existing operation intent. `job_read` includes the original execution
operation ID and `origin_request_id`; operation recovery reports the same
origin. Retrying an operation retains the original job and origin, while the
current tool call has a different request trace. Old records can still be found
by operation/job ID but explicitly report that their original request trace is
unavailable. Historical request IDs are never fabricated.

The additive `operation_traces` table and lookup indexes leave schema version 1
and existing operation fingerprints intact. Tracing is attached at admission,
not when a reader happens to inspect a result. Native desktop actions retain
their separate observation/action store; this coding-operation recovery does not
claim to be a complete desktop audit API.

A request ID is a correlation label, not an authenticated actor or subagent ID.
A returned response is not proof of delivery to a model or user interface.
`trace.client_receipt` explicitly remains unconfirmed. Requests rejected before
they reach a WB handler cannot acquire a WB tool execution receipt.

## Tool inventory and instruction prefix

Context includes the tool inventory collected from actual registrations: 13
entries, including 5 read-only tools, with a deterministic SHA256 of sorted names
and safety annotations. The fingerprint scope is explicit: it excludes tool
descriptions and input schemas, and it does not establish client visibility.
The integration test separately compares the context input shape with the legacy
three parameters; the old/new process harness compares all 13 input schemas and
annotations. No new named parameter is necessary for the recovery path.

The first 512 characters of server instructions prioritize staying on the
selected WB coding channel, recovering earlier outcomes before reporting blocked,
keeping identifiers/cursors, avoiding uncertain replays, and checking real exit
codes plus deployment evidence. They do not ban necessary research tools or
claim that all first-party/custom tools are mutually exclusive.

## Outcome interpretation

`intent_state=done` means the intent/result was recorded, not that a command
succeeded. Execution receipts reference actual job states and exit codes. Pending
intents, stale heartbeats, missing results and partial writes remain explicit.
`result_recorded` is not a deployment verdict. Model-authored checkpoints remain
labelled as such and must be checked against their referenced evidence.

When write tools are unavailable, first recover the known work or operation,
then inspect its job log. Report inability to submit a new write separately from
the verified status of earlier work. Never infer nonexecution from a missing
tool, and never infer deployment success just from a command returning zero.
