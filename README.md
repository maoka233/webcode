# Webcode

[![CI](https://github.com/maoka233/webcode/actions/workflows/ci.yml/badge.svg)](https://github.com/maoka233/webcode/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[简体中文](README.zh-CN.md) · [Recovery Demo](docs/recovery-demo.md) · [Releases](https://github.com/maoka233/webcode/releases)

Webcode is a self-hosted [Model Context Protocol](https://modelcontextprotocol.io/) server for running coding tasks on your own machines. An MCP client—such as [Grok Build](https://github.com/xai-org/grok-build) or Grok Remote MCP—can open a project, edit files and start a shell command. If the client disconnects during a build, reconnect with the job ID to read the exit code and the output you missed.

A command runs in a separate process on the machine that owns the project. The node records the job and its operation ID in SQLite. If a client loses the response to an `exec` request, it can look up the operation or retry with the same ID. A retry of the original request returns the existing job.

```mermaid
flowchart LR
  Client["Grok Build / MCP Client"] -->|Streamable HTTP or stdio| GW["Webcode Gateway"]
  GW -->|Routed by work_id| Node["Webcode Node"]
  Node --> DB[("SQLite State\njobs · cursors · op_id")]
  Node --> Runner["Detached Job Runner\nsurvives node restart"]
```

## Watch a job survive a restart

The built-in demo starts a shell command that prints `before`, waits six seconds, prints `after`, and appends `once` to a file. While the command is sleeping, the demo closes the gateway connection and kills the node process that served the request. It reconnects, reads from the saved output position and submits the original operation again.

| Check | Observed result |
| --- | --- |
| Read the original job after restarting the node | Exit code `0`; the saved cursor returns only `after` |
| Submit the same operation ID and command again | The original job ID is returned |
| Read the marker file | Its entire contents are `once` |

Run this from the repository root on macOS or Linux with Go 1.27.1. The demo creates an isolated node, gateway and temporary credentials on your own computer.

```sh
demo_dir="$(mktemp -d)"
go build -trimpath -o "$demo_dir/webcode" ./cmd/webcode
"$demo_dir/webcode" selftest --out "$demo_dir/result"
```

Read the [reproduction and checked results](docs/recovery-demo.md), including the [proposed Grok Remote MCP test](docs/recovery-demo.md#a-proposed-grok-remote-mcp-test), or inspect the [test that stops and restarts the node](internal/selftest/selftest.go).

## Connect a client

```sh
mkdir -p bin "$HOME/webcode-projects"
go build -trimpath -o bin/webcode ./cmd/webcode
./bin/webcode serve \
  --node local \
  --root "$HOME/webcode-projects" \
  --state "$HOME/.local/share/webcode/local" \
  --listen 127.0.0.1:7331
```

Use Streamable HTTP at `http://127.0.0.1:7331/mcp` in a compatible client. Check the node at `http://127.0.0.1:7331/healthz`. For a stdio client, have the client launch the same command with `--stdio` in place of `--listen 127.0.0.1:7331`. On Windows, build `./cmd/webcode` as `webcode.exe` and supply absolute paths for your project and state directories.

### Connect from Grok Build

Register the local Streamable HTTP node with [Grok Build](https://github.com/xai-org/grok-build) via the CLI:

```sh
grok mcp add --transport http webcode http://127.0.0.1:7331/mcp
grok mcp doctor webcode
```

Or declare it statically in `~/.grok/config.toml` (or project-scoped `.grok/config.toml`):

```toml
[mcp_servers.webcode]
url = "http://127.0.0.1:7331/mcp"
```

For stdio transport without running a separate listener:

```sh
grok mcp add webcode -- /path/to/webcode serve --node local --root "$HOME/webcode-projects" --state "$HOME/.local/share/webcode/local" --stdio
```

Start with `workspace_open` and keep the returned `work_id`. Use it with `read`, `search`, `edit` or `exec`. An edit can require the SHA-256 returned by `read` so a concurrent change is detected. For a running command, save the `job_id` and the `next_cursor` returned with each read. For a lost submission response, `context` can look up `operation:<operation_id>`. The [recovery reference](docs/reliability-026.md) gives the arguments and response fields.

## Connect more machines

A gateway presents one MCP endpoint and routes each work handle back to its node. Jobs and logs stay on that node. Shell commands run with the node user's operating-system permissions. Keep the single-node example on loopback and configure authentication before making it remotely accessible.

- [Node setup and certificate pairing](docs/node-quickstart.md)
- [Gateway routing](docs/gateway.md) and [HTTPS tunnel nodes](docs/cloudflare-nodes-029.md)
- [OAuth login and PKCE](docs/oauth-login.md)
- [Optional desktop controls](docs/computer-use.md)

## Development

The [Go module](go.mod) declares Go 1.25 and selects the Go 1.27.1 toolchain. It uses the official Go MCP SDK and a local SQLite database. The [job runner](internal/node/runner.go), [node recovery tests](internal/node/recovery_test.go) and [gateway recovery test](internal/gateway/recovery_test.go) cover different parts of the execution path.

```sh
go test ./...
RN_NEXT_RUNNER_RACE=1 go test -race ./...
go vet ./...
```

## License

Project code is available under the [MIT License](LICENSE).
