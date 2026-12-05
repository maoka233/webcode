# Computer Use

Computer Use is an optional native execution capability. The current source exposes a stable **13-tool** MCP contract: the original 11 development tools plus `computer_observe` and `computer_act`. Enabling/disabling native execution does not dynamically remove tools. Previously deployed 11-tool binaries remain unchanged until an explicit deployment.

This implementation executes bounded desktop actions; it is not a model agent, a browser DOM driver, a remote-desktop viewer, or a completed browser OAuth login service.

## Native configuration

Native execution requires macOS 14 or later, an interactive login desktop, and the user's Screen Recording and Accessibility/input permissions. Linux can run the core and synthetic protocol tests, but has no native GUI driver in this version. Windows native computer use is not implemented.

Build a fresh helper bundle with the Apple SDK:

```sh
sh scripts/build-macos-helper.sh /absolute/new-release/WebcodeComputer.app
```

The build script refuses to overwrite an existing bundle and does not install it, start a service, grant permissions, or change System Settings. The default ad-hoc signature is for development only; a production helper needs a stable signing identity. Permission persistence, login-session startup and real desktop actions require separate native acceptance.

Configure the selected **node process**, not the gateway or the requesting shell:

```text
WEBCODE_COMPUTER=1
WEBCODE_COMPUTER_HELPER=/absolute/new-release/WebcodeComputer.app/Contents/MacOS/webcode-computer-helper
```

Without explicit enabling, both tools report `computer_disabled` after validating the work. The helper path must be absolute and executable. The node's `context` reports `computer_native_platform`, `computer_enabled` and `computer_permissions: not_probed`; these configuration flags do not claim that GUI permissions are ready.

All nodes running as the same macOS user share this private directory:

```text
~/.local/share/webcode/computer/
```

Do not give each node or workspace a different desktop-state directory: they share one mouse/keyboard/login desktop. Operation keys also include the persisted node instance, so unrelated nodes do not confuse each other's operation IDs.

## Observe, act, verify

Call `computer_observe` with an explicit `work_id` and optional stable `display_id` (not a display index). The result contains a bounded PNG/JPEG MCP image, image dimensions, global desktop geometry, foreground application, capture time, desktop generation, ownership and an `observation_id`.

`computer_act` accepts `work_id`, `operation_id`, the latest `observation_id` and 1-10 actions. Supported actions are `click`, `move`, `drag`, `type`, `key`, `scroll`, and `wait`. Pointer coordinates are pixels in the returned image, with the origin at its top-left. The engine maps them to the selected display's global Core Graphics points, including scaling and negative monitor origins. Old pre-release `display` index inputs and unbound coordinates are deliberately rejected rather than interpreted ambiguously.

Example request shape (replace the IDs with actual results):

```json
{
  "work_id": "<actual work_id>",
  "operation_id": "form-action-001",
  "observation_id": "<latest observation_id>",
  "actions": [
    {"type": "click", "x": 220, "y": 140},
    {"type": "type", "text": "Example"},
    {"type": "key", "key": "tab"}
  ]
}
```

The whole batch is validated before dispatch. Observations expire after 45 seconds and are invalidated by a new observation for the same work, desktop generation change, changed foreground application, display geometry, login session or permissions. This does not detect every possible content change inside an unchanged application; keep batches short and verify the resulting image.

A nonblocking cross-process file lock serializes observation and action calls; a 90-second lease prevents different works from alternately grabbing the same desktop. The helper inherits the lock descriptor, retaining the lock if its owner exits before the helper. An expired lease never bypasses an active execution lock.

Release ownership when done:

```json
{"work_id":"<actual work_id>","operation_id":"release-001","mode":"release"}
```

## Results and retry rules

`input_dispatched` means the requested native events were sent, **not** that an application accepted them or a task succeeded. `application_effect_verified` remains false. Inspect `actions_dispatched`, `error` and the new screenshot. Partial/unknown results are preserved as structured tool data through the gateway, like job status; a successful MCP transport envelope is not task success.

The execution intent is durably recorded before input. Retrying with the same operation ID and identical arguments never repeats the input. Different arguments with the same ID report a conflict. An unfinished intent remains `unknown`; do not change IDs merely to replay an uncertain click. Records created by the earlier uncommitted desktop prototype are detected and must be inspected instead of replayed through the new engine.

Replay returns recorded metadata, not a misleadingly fresh screenshot. `screenshot_not_replayed` tells the caller to request a new observation. Screenshots and typed text are not stored in the desktop operation journal; request fingerprints and outcome metadata are retained. At 4096 records, new actions stop rather than silently evicting deduplication history. Explicit operator archival is required; automatic cleanup has not been implemented.

Actions are bounded to 10 items, 8192 UTF-8 text bytes and a combined drag/wait budget of 5 seconds. Native calls have a 15-second timeout. These bounds limit unobserved work; they do not replace application-level verification.

## Local operator control

Build `./cmd/computer-control` as a local operator utility. It uses the same OS-user-wide state directory:

```text
computer-control pause
computer-control status
computer-control resume
```

Pause writes a sentinel without waiting for a running batch; both parent and native helper check it. Resume is local and explicit, invalidates old observations, and clears the lease only after acquiring the execution lock. There is no remote MCP command that silently clears an operator pause. Native code does not suppress the user's hardware input. Automatic detection of every form of human takeover is not implemented; local pause is the explicit control.
