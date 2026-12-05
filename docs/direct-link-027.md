# Fixed owner URL — 0.2.7-dev

An opt-in direct MCP endpoint is added alongside the existing OAuth `/mcp`.
The endpoint is `/direct/<64-lowercase-hex-characters>/mcp`. The path is a bearer
credential generated from 32 random bytes, not anonymous public shell access.
Clients use Streamable HTTP and no OAuth login or Authorization header. The
same backend, 13 tool definitions, work handles, jobs and operation deduplication
are used by both endpoints. Platform tool approvals remain independent.

## Configuration and lifecycle

`server.json` accepts optional `direct_link_file`. Relative paths resolve beside
the configuration file. The credential file must be a private regular file
(0600), contain the 64-character hex value with an optional newline, and be no
larger than 128 bytes. Never put production credentials in source control.
The loader never generates or rotates a key on startup. Persistence outside the
application bundle keeps the URL stable across restarts and ordinary updates.
There is no configured expiry; domain/tunnel/node availability is still needed.

This option is additive and requires existing OAuth configuration: it cannot
silently turn the original `/mcp` into a public endpoint. Removing the option
and restarting disables direct access. Replacing the credential file and
restarting rotates the URL. Existing OAuth issuer/tunnel configuration need not
change. Any rollback to an older binary must restore its original server.json
because older releases reject the new configuration key.

Anyone possessing the complete URL has the node owner's tool access. Treat it
like a password. Application request logs use only fixed public route names;
all other paths are redacted, and the direct request URI is replaced with `/mcp`
before reaching MCP. This does not promise redaction in clients, browser
history, reverse proxies or independently configured edge access logs.

## Request handling

The capability is checked with a fixed-length constant-time comparison. The
path is exact: wrong, disabled, percent-encoded, trailing-slash or query-bearing
paths return 404 without OAuth challenges or normalization redirects. Valid
responses use no-store, no-referrer and noindex headers. Canonical Host checks
remain active; supplied Origin is validated for every method, and the existing
cross-origin request protection is retained. MCP framing and method handling
remain in the official SDK.
