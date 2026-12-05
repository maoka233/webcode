# Custom stationary mouse hold — 0.2.11-dev


## Implementation and scope

This is an explicit Webcode native-input extension. Stock Peekaboo is not patched, replaced, or implicitly bypassed. Its `click --long-press` still means the existing 1.2-second gesture. New configurable holds use `backend=native`, a fresh native observation, and a single action of type `long_press`. Help is available through the same `computer_observe` tool with `tool=help, arguments.tool=long_press`, even when Peekaboo is the configured default.

No extra MCP tool, model, tunnel, service, or permanently held mouse state is introduced. The node's existing native helper performs one mouse-down, a stationary timed wait, then one mouse-up. Left/right/middle are supported. No repeated clicks, drag, or movement events simulate the wait.

## Usage

First focus the intended target and obtain a native observation:

```json
{"work_id":"WORK","backend":"native"}
```

Then call `computer_act` with its returned observation ID:

```json
{
  "work_id": "WORK",
  "backend": "native",
  "operation_id": "hold-once-001",
  "observation_id": "OBSERVATION",
  "actions": [{"type":"long_press","x":420,"y":360,"button":"left","hold_ms":5000}]
}
```

Coordinates are pixels in that native screenshot, not Peekaboo window coordinates or arbitrary physical screen pixels. A Peekaboo observation is not silently converted to a native one. Only a single long-press action is allowed per request. `hold_ms` must be an integer from 1 through 60000; omit it for 1200. Zero, fractions, unrelated-action duration fields, or combinations with other actions are rejected before dispatch. The fixed Peekaboo flag does not accept this native parameter.

The native action/helper timeout adds the requested hold to the ordinary 15-second processing budget. Gateways extend only explicitly valid native hold calls and clone their HTTP client/transport for that call; ordinary timeouts remain unchanged. Caller cancellation still takes precedence. A caller requesting a long hold must permit enough HTTP time for the hold plus startup and follow-up capture; the gateway default no longer independently cuts a valid 22-second hold off at 20 seconds.

## Cancellation and receipts

Mouse-down/up events are preallocated before dispatch. The helper's noncancellable release path executes after a normal wait or a cancellation, local pause, desktop change or detected owner exit. Its wait checks at 25ms intervals. An already pressed mouse button is not taken over. A newer user pointer position is preserved when posting release.

`mouse_hold` records `requested_ms`, measured `elapsed_ms`, the button, `released`, and `interrupted`. Here `released=true` means the native helper posted its preallocated mouse-up; it is not an application-delivery or business-success assertion. macOS permission revocation, killing the helper itself, or machine/power loss cannot yield an unconditional delivery guarantee. No process can provide a receipt after it is killed.

An interrupted gesture that already posted down remains partial, with its release metadata, rather than being represented as if nothing happened. The existing operation journal retains the result. The same operation ID does not post another down/up pair, and a changed duration using the same ID is a conflict. Gateway transport cancellation does not authorize replay under a new ID.

**HTTP disconnection is protocol-specific.** The installed official Go SDK 1.8.0 propagates HTTP cancellation for requests carrying protocol `2026-07-28` or newer (the matching `MCP-Protocol-Version` header and per-request `_meta` are required). An observed client disconnect on that path cancelled a 10000ms hold and produced one mouse-up plus an interrupted receipt. Legacy 2025 protocol requests do not interpret network disconnect as cancellation: the explicitly requested finite gesture continues to its deadline, then releases once. The 1500ms legacy-disconnect acceptance verifies this separately. Never claim that every dropped legacy connection causes immediate release. Explicit local pause/helper cancellation/owner exit are separate signals; killing the helper or power loss cannot produce a release guarantee.

The acceptance harness waits for the original operation's post-capture gate to finish before inspecting its replay receipt. A `desktop_busy` response during this short interval does not mean mouse-up failed. It retries only the identical operation ID/arguments and never resubmits under a new ID.
