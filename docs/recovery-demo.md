# Reproduce a job surviving a disconnected client

This walkthrough runs a local MCP client, a gateway and a node on one computer. All three use the public Webcode source. The test creates its own temporary certificates and starts a real shell process. You can run it without an AI model, a cloud account or a pre-existing Webcode server.

## Run the demo

From the repository root on macOS or Linux with Go 1.27.1:

```sh
demo_dir="$(mktemp -d)"
go build -trimpath -o "$demo_dir/webcode" ./cmd/webcode
"$demo_dir/webcode" selftest --out "$demo_dir/result"
```

The output directory must be new. The full JSON report and the test node's state stay in that local directory. To print only the checks relevant to this example, use Python 3:

```sh
python3 - "$demo_dir/result/report.json" <<'PY'
import json
import sys
from pathlib import Path

report_path = Path(sys.argv[1])
report = json.loads(report_path.read_text())
steps = {step["name"]: step["passed"] for step in report["steps"]}
for name in ("task_running_before_restart", "frontend_restart_and_cursor", "operation_deduplication"):
    print(name, steps[name])
marker = next(report_path.parent.rglob("marker"))
print("marker contents", repr(marker.read_text()))
print("checks passed", sum(steps.values()), "of", len(steps))
PY
```

## Observed output

This excerpt was reproduced on macOS arm64 with Go 1.27.1, building from [public commit 257d62e](https://github.com/maoka233/webcode/commit/257d62ea279791d32e0d2544f9701a4a3c1bcb13). The executable reported version `0.2.11-dev`.

```text
task_running_before_restart True
frontend_restart_and_cursor True
operation_deduplication True
marker contents 'once'
checks passed 15 of 15
```

## What the checks establish

1. The client starts a job. On macOS and Linux the command prints `before`, sleeps for six seconds, prints `after`, then appends `once` to a marker file. While the command is still running, the client records the job ID and the output cursor immediately after `before`.
2. The test closes the client session and kills the node process serving MCP requests. It starts a new node process with the same state directory, opens a new gateway session and reopens the original work handle.
3. The original job exits with code zero. Reading from the saved cursor yields exactly `after\n`. Submitting the original command with the same operation ID returns the same job ID, and the file contains exactly `once`.
4. Other checks in the same suite exercise stale-edit detection, stdin delivery, cancellation, timeout and reconnecting to a saved checkpoint.

This run exercises a client disconnect and a node frontend restart while the operating system and detached job runner remain up. The [test implementation](../internal/selftest/selftest.go) shows the process termination, reconnection and on-disk assertion. The [runner](../internal/node/runner.go) owns the child command and its output.

## A proposed Grok Remote MCP test

The 15 results above come from the local test client. The next experiment is to run the same six-second job on a disposable node through [Grok Remote MCP Tools](https://docs.grok.com/developers/tools/remote-mcp). Once the job starts, interrupt the tool connection, restart the node frontend and let Grok recover the operation. Compare the original and recovered `job_id`, the output after the saved cursor and the marker file. A pass requires one job ID, exit code zero, exactly `after\n` after the cursor and one marker write. A second job ID, repeated output, a second write or an unrecoverable operation is a reproducible failure to report.
