# HTTPS / Cloudflare Tunnel nodes (0.2.9)

A node does not need a public IP, an inbound router port, or Tailscale. A public HTTPS hostname can forward through Cloudflare Tunnel to the node's loopback HTTP listener. This is a new gateway-to-node transport, not a replacement for the existing mTLS transport or the gateway's user-facing OAuth.

```text
MCP client -> authenticated Webcode gateway -> HTTPS node hostname
                                            -> Cloudflare Tunnel -> loopback Webcode node
```

## The two transport options

Each `gateway.nodes` entry must choose exactly one:

- `tls`: existing end-to-end mutual TLS with CA/client certificate and SPIFFE node identity. Suitable for direct/private-network/Tailscale connections.
- `https_auth`: normal HTTPS hostname verification plus a dedicated per-node secret. Suitable for Cloudflare Tunnel or another trusted reverse proxy. `ca_file` is optional for a private CA; the default is the OS public trust store. There is no insecure certificate switch.

The second option still pins `node_id` and the persistent `instance_id` in every request and checks both response headers and the native context result before writes. `rn1:` work handles, operation deduplication, detached jobs, log cursors and checkpoint recovery do not change. Failed authentication, a redirected edge, an unavailable edge and a replaced node are reported distinctly. No failed or uncertain write is automatically replayed or routed to another node.

## Prepare a new node

Initialize its own persistent state and read its identity on that machine:

```sh
webcode identity --state /absolute/private/node-state --node laptop --root /absolute/projects
```

Use the returned instance ID, not an example or a different machine's ID:

```sh
webcode node-link --node laptop --instance inst_REPLACE_WITH_REAL_32_HEX_ID \
  --endpoint https://laptop.example.com/mcp --out /absolute/private/laptop-link
```

The command creates `node.token`, `node.json` and `gateway.json` in a new private directory. It does not publish the secret, create a Cloudflare resource, restart anything, rotate an existing bundle or overwrite an existing server configuration. It reports only paths and non-secret identity information.

For a new node, run:

```sh
webcode serve --state /absolute/private/node-state --node laptop --root /absolute/projects \
  --listen 127.0.0.1:7331 --config /absolute/private/laptop-link/node.json
```

Configure a named Cloudflare Tunnel hostname `laptop.example.com` to forward to `http://127.0.0.1:7331`. The forwarded Host must be `laptop.example.com`, matching `allowed_host`. Use an authenticated, stable named tunnel for ongoing deployment. It requires outbound connectivity; it cannot solve the node's entire Internet connection going offline.

On the gateway machine, securely copy the private bundle (or only its token and gateway configuration) outside the repository. Relative file paths are resolved against the configuration file on each machine. Merge the generated node entry into the existing registry; do not overwrite the gateway's OAuth/TLS settings. For an isolated CLI test:

```sh
webcode gateway --stdio --config /absolute/private/laptop-link/gateway.json
```

A gateway may mix HTTPS/CF nodes and mTLS nodes. The current fixed limit remains 16 explicit nodes. The gateway performs HTTPS requests to the node domain; it does not require a `cloudflared` client or Tailscale on the gateway machine for this mode.

## Existing OAuth node

Add `node_auth_file` to the existing node server configuration, leaving its `oauth`, `allowed_host`, `direct_link_file`, state directory and node identity unchanged. Do not replace it with the generated minimal `node.json`:

```json
{
  "allowed_host": "node.example.com",
  "node_auth_file": "/absolute/private/node.token"
}
```

The snippet shows only the new node-hop field plus Host; preserve other existing fields. The private node header is `X-Webcode-Node-Token`. Its absence retains the original OAuth flow. An explicitly invalid private header is rejected instead of falling back to another authentication method. Nodes without OAuth require the private credential for `/mcp`. `/healthz` remains deliberately non-sensitive.

The gateway discards incoming Authorization, Cookie, proxy credentials and Cloudflare Access headers before adding its own node-specific credentials. The node removes those hop credentials before dispatching business tools. Each node should use a distinct random token; do not reuse an OAuth token, URL credential or Cloudflare Tunnel token.

## Optional Cloudflare Access service authentication

For a hostname additionally protected by Cloudflare Access, configure a Service Auth policy and add a service-token pair to this node entry:

```json
{
  "node_id": "laptop",
  "instance_id": "inst_REPLACE_WITH_REAL_32_HEX_ID",
  "endpoint": "https://laptop.example.com/mcp",
  "https_auth": {
    "token_file": "laptop-node.token",
    "cloudflare_access": {
      "client_id_file": "access.id",
      "client_secret_file": "access.secret"
    }
  }
}
```

Both Cloudflare values are required together, stored as private single-line files. Access service authentication is separate from the Webcode node token: Access authenticates the gateway at the edge, Webcode authenticates it again at the origin. Access HTML login redirects are not followed; unattended gateway calls need the service policy, not an interactive login. Existing Cloudflare account configuration is never inferred or modified by `node-link`.

## Credential lifecycle and trust boundary

Secrets are loaded at process startup. To rotate, distribute a new private token to the matching gateway entry and node, then reload/restart those Webcode frontends during an appropriate window. Old-token requests fail; no downgrade to plaintext or anonymous access occurs. The node's persistent state must remain in place when replacing the binary. Do not initialize a fresh state directory to make a mismatching gateway entry work.

Ordinary HTTPS through Cloudflare trusts Cloudflare's TLS termination. It is not end-to-end mTLS and is not advertised as such. Keep the mTLS path for deployments needing that property. Behind a same-machine tunnel, the node can listen only on loopback. A non-loopback node listener still requires TLS, authentication and an explicit Host.
