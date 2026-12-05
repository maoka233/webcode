# Peekaboo desktop backend


A call containing only `work_id` preserves the whole-desktop, image-only screenshot contract. Request semantic UI elements with explicit `tool=see` and an application/window target. `focus_window` uses the exact resolved window ID; it does not inject legacy snapshot arguments. This is intentional compatibility with the installed Peekaboo CLI, not a fallback after an error.

## Division of responsibilities

Webcode remains the work, file, job, checkpoint and operation-recovery service. On macOS, Peekaboo is the preferred desktop implementation once its configured GUI Bridge passes native acceptance. Its installed CLI performs capture, Accessibility element lookup, application/window targeting and input. No Peekaboo agent, model provider, API key, AI analysis or OCR is invoked by this adapter.

The previous native helper is retained as an explicit rollback backend. It is not automatically selected after a Peekaboo error or an uncertain input result. The work/job APIs are unchanged and the public MCP tool set remains the same 13 tools.

## Configuration

Set the following environment variables on the actual node service, not just a requesting shell:

```text
WEBCODE_COMPUTER=1
WEBCODE_COMPUTER_BACKEND=peekaboo
WEBCODE_PEEKABOO_CLI=/absolute/path/to/verified/peekaboo
WEBCODE_PEEKABOO_SOCKET=/Users/USER/Library/Application Support/Peekaboo/bridge.sock
```

The native helper configuration may remain installed for explicit rollback. Existing installations without a backend selection remain native until an accepted rollout changes their configuration. `context.capabilities.computer_backend` reports the selected backend; configuration is not proof that its GUI session or permissions are ready.

The adapter uses the absolute CLI path and an explicit `--bridge-socket` for every command. It does not discover another daemon, use `--no-remote`, grant permissions, change existing app authorization, or launch an independent model. The Peekaboo GUI Bridge must be running in the intended logged-in and unlocked desktop session, with the appropriate user-granted permissions.

This implementation was developed against the installed Peekaboo 4.3.3 CLI. Its local `mcp serve` startup returned `Failed to start MCP server: unavailable` during schema discovery, so the adapter deliberately uses the documented CLI/JSON interface instead of depending on that optional server. This is still the real Peekaboo desktop implementation, not a reimplementation of its native events.

## Two entry points, full semantic results

`computer_observe` accepts `backend`, `tool`, and `arguments`. For Peekaboo, `tool=help` lists the available schemas, or `arguments={"tool":"click"}` returns one schema. Available read-only operations are `see`, `apps`, `windows`, `screens`, and `status`.

```json
{"work_id":"WORK","tool":"see","arguments":{"app":"com.apple.TextEdit","window_id":123}}
```

`see` returns a bounded MCP image, an `observation_id`, and the original successful Peekaboo `backend_result.data`, including its AX element IDs, snapshot reference, coordinate context and any incomplete-evidence warnings. App/window inventory and permission queries do not create a visual observation or authorize subsequent input. They must be followed by `see` on the chosen target.

`computer_act` accepts one Peekaboo operation per call, a stable `operation_id`, and the latest `observation_id`:

```json
{"work_id":"WORK","operation_id":"click-save-001","observation_id":"OBS","tool":"click","arguments":{"on":"ELEMENT_ID"}}
```

Available operations are `click`, `type`, `key`, `scroll`, `move`, `drag`, `focus_window`, and `menu_click`. They delegate to Peekaboo's actual click/type/press/scroll/move/drag/window focus/menu click commands. Menu and window actions are not emulated with guessed pixel locations.

The saved snapshot and selected app/window target are injected into supported operations. A conflicting supplied snapshot or selected target is refused before dispatch. After an operation, webcode attempts a new `see` of the same selected target and returns that new observation. Focus or scene changes may invalidate the underlying snapshot; observe again rather than reusing an old element reference. A failed follow-up screenshot does not cause input to repeat.

Use `foreground=true` deliberately when interaction requires the shared physical pointer or global keyboard focus. Peekaboo's background capabilities remain the default for applicable targeted operations. This adapter never silently promotes an unsuccessful background action to foreground input.

### Coordinates and units

Prefer AX element IDs for buttons and fields. The inline JPEG is resized to at most 1280 pixels wide and 3200 pixels high. The response states its original screenshot dimensions as well. Peekaboo `at`, `from`, and `to` retain its documented logical-coordinate conventions; they are NOT automatically interpreted as webcode native-backend preview pixels. Use the returned Peekaboo coordinate context to convert a deliberate pixel target. Scroll `amount` is Peekaboo ticks, not the native helper's pixel delta.

The existing native request shape remains available with `backend=native` and `actions`; a Peekaboo call containing native `actions` is rejected with guidance rather than guessed or silently routed elsewhere.

## Recovery and error behavior

Both backends use the same OS-user-wide desktop lock, ownership lease, local pause, work identity and operation-ID directory. A Peekaboo input intent is persisted before dispatch. Repeating the same operation ID and original arguments returns its recorded outcome without invoking input again. Changing arguments or reusing a native operation ID for a Peekaboo action is a conflict. Unfinished intents and lost confirmations remain unknown.

The operation journal retains routing/outcome metadata, not images, typed text or raw backend echoes. Temporary webcode capture files are deleted after their image has been loaded. Peekaboo manages its own snapshots/cache separately; this adapter does not silently purge another application's cache.

`backend_completed` means that the CLI reported completion, not that a user's business task succeeded. The raw backend reply is preserved and `application_effect_verified` remains false until the caller verifies the new UI/result. Nonzero exit status cannot masquerade as a successful CLI result. Explicit upstream observation failures retain their errors and are not published as screenshots. Mutating-operation failures remain distinct from proof that no action occurred.

The local operation lock is inherited by the CLI subprocess, but it does not claim ownership over every client of the independent GUI Bridge. Other programs invoking Peekaboo directly are outside webcode's own lease. Do not issue concurrent desktop actions from separate clients during native acceptance.
