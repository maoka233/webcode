# Peekaboo input additions — Webcode 0.2.10-dev

The original Peekaboo GUI Bridge remains responsible for desktop input. This release fills gaps in Webcode's CLI adapter; it does not add another input engine, change permissions, or introduce a fallback after failed input. The public MCP contract remains 13 tools.

## Exposed arguments

`computer_act` with `tool=click` now accepts the existing `right` and `double`, plus:

- `middle: true`: center-button click.
- `triple: true`: native triple-click, not three separate MCP calls.
- `long_press: true`: stationary mouse-down, hold for the installed native duration (1.2 seconds), then mouse-up. Requires explicit `foreground: true`.
- `input_strategy`: one of `actionFirst`, `synthFirst`, `actionOnly`, `synthOnly`.

Only one click-kind flag may be true. False flags are omitted from CLI arguments. Long press does not expose separate persistent mouse-down/mouse-up or an arbitrary hold time. Native modifier/target restrictions are still reported by Peekaboo rather than bypassed.

`input_strategy` is also exposed for `type`, `key` (native `press`), `scroll`, `move` and `drag`; these commands advertise the option in the installed CLI. The option is per-operation. Omission retains the backend's existing default; Webcode does not force synthOnly globally or silently add foreground. Read-only observations never accept an input strategy.

For deliberate foreground mouse events in a canvas, use a fresh exact-window observation and:

```json
{
  "work_id": "WORK_ID_FROM_OPEN",
  "operation_id": "unique-click-id",
  "observation_id": "OBSERVATION_ID_FROM_SEE",
  "tool": "click",
  "arguments": {
    "at": "280,190",
    "middle": true,
    "foreground": true,
    "input_strategy": "synthOnly"
  }
}
```

Coordinates follow Peekaboo's native logical/window-relative conventions, not resized preview pixels. `computer_observe tool=help arguments={"tool":"click"}` exposes the live argument schema and constraints.

## Recovery

The operation fingerprint includes click kind and strategy. Reusing the same operation ID returns the original receipt without injecting input again; changing its strategy or click kind is a conflict. Unsupported strategies, non-boolean click flags, conflicting click kinds and background long presses are refused before recording an input intent. A lost receipt remains unknown and never triggers another click or switches backend.
