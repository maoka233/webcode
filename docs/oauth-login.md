# Single-owner OAuth login

`cmd/webcode-auth` is the authorization-server companion for the existing webcode MCP resource server. It replaces the installed JWKS-only issuer when configured with the same signing identity and issuer URL. This is OAuth authorization code with PKCE, not OpenID Connect and not a multi-user account system.

## Linking from ChatGPT

Use `https://webcode.legacy.example.test/mcp` with OAuth and Dynamic Client Registration (DCR). Client ID and client secret are registered automatically. The recommended scopes are `rn:control offline_access`. Do not enable an OIDC-only setting or request unsupported openid/email/profile scopes.

ChatGPT discovers `/.well-known/oauth-authorization-server` on the issuer. Metadata includes the authorization/token/registration endpoints, S256 and issuer identification. Registered callbacks are pinned exactly. The permitted registration policies are the stable `https://chatgpt.com/connector_platform_oauth_redirect` and a canonical `https://chatgpt.com/connector/oauth/{callback_id}`. Arbitrary domains, wildcard registered callbacks, fragments, query strings and encoded paths are rejected. CIMD and private_key_jwt are not advertised in this implementation; choose DCR.

The user authenticates using the installation's locally generated Webcode owner password and explicitly approves access. This is not an OpenAI password, an API key, a bearer token or a Cloudflare tunnel credential. Client-provided names on the consent page are not verified identity claims.

The owner password is stored under the configured private OAuth state directory. For example:

```text
<install-dir>/issuer/oauth/owner-password.txt
```

Read it locally and paste it only into the correct HTTPS webcode-as authorization page. It is generated from 256 random bits, mode 0600, and is never printed by the setup command or returned by HTTP. No username is required. Future linking prompts can reuse this password; each new authorization still requires explicit consent. Refresh tokens avoid repeated login for an already authorized connection.

## Protocol and state

Endpoints:

- `GET /.well-known/oauth-authorization-server`: RFC 8414 metadata.
- `GET /jwks`: existing public Ed25519 verification key.
- `POST /oauth/register`: bounded DCR; supports none, client_secret_basic and client_secret_post.
- `GET/POST /oauth/authorize`: login plus consent; browser-bound CSRF protection.
- `POST /oauth/token`: authorization_code + mandatory S256 PKCE, or refresh_token.
- `POST /oauth/revoke`: revoke a refresh-token family for its bound client.

The old `/token` remains 404. A malformed or anonymous request to the new `/oauth/token` receives an OAuth error, never an owner credential. Password and client-credentials grants are not implemented.

Authorization transactions expire after 10 minutes and allow at most five incorrect password attempts. Authorization codes expire after two minutes and are consumed transactionally once. They are bound to client, exact redirect URI, resource and code challenge. Every redirect response contains the exact issuer (`iss`) and echoes client state.

Access tokens use the existing signing identity and owner subject, contain the exact MCP audience, and expire after 10 minutes. The `offline_access` scope permits rotating refresh tokens with a maximum family lifetime of 30 days. Replaying a consumed refresh token revokes its family; replaying a valid bound authorization code also revokes its refresh family. Stateless access JWTs already issued remain valid until their short expiration; this implementation does not claim instantaneous JWT revocation.

Clients, pending consent, code hashes, refresh-token hashes and revocation families are persisted in private SQLite state under `issuer/oauth/state.db`, using WAL and FULL synchronous transactions. Client secrets are hashed. Raw codes, refresh tokens, login passwords and HTTP request bodies are not written to that database or server logs. The login password exists only in the private owner-password file. Registry and live-record bounds fail closed instead of deleting valid clients or de-duplication records. Public endpoints have bounded requests and rate limits.

## Build and deployment

```sh
go build -trimpath -o /absolute/new-build/webcode-auth ./cmd/webcode-auth
python3 scripts/deploy-auth-macos.py \
  --install /absolute/private/webcode-install \
  --binary /absolute/new-build/webcode-auth \
  --source-head "$(git rev-parse HEAD)"
```

The deployment script updates only `dev.webcode.public.issuer`. It preserves the MCP app, both tunnel processes, JWT keys and existing installation manifest. It creates immutable `auth-releases/<sha256>/webcode-auth`, an `auth-runtime.json` manifest, and a private recovery record. Failed local discovery restores the previous LaunchAgent. Public complete-flow verification is an additional required rollout step, not inferred from local health.

The companion shares existing `issuer/signing.key` and `issuer/jwks.json`; do not rotate either simply to enable OAuth. Re-running `init-owner --state ...` does not replace an existing login credential.

The older all-in-one `webcode deploy install`/`rollback` implementation predates this companion and can rewrite the issuer LaunchAgent back to its JWKS-only command. For authorization-server upgrades use this script and preserve `auth-runtime.json`; do not invoke the old installer over this setup without first reconciling its issuer service definition. Keep this deployment constraint explicit in future handoffs.

## Verification

Tests exercise consent/CSRF/origin, all three client authentication methods, exact redirect/resource binding, PKCE failures, denial, one-use codes, refresh rotation and family revocation, persistence across reopen, malformed and bounded requests, and actual MCP SDK HTTP sessions with genuinely signed JWTs. Native GUI availability is unrelated to these tests.

A full live check must obtain a token through login/consent/code exchange (not the local MintToken shortcut), connect to the MCP endpoint, refresh and connect again, then revoke the test grant. The self-check must not follow a synthetic authorization redirect into ChatGPT or print any credential. User completion of the ChatGPT app-creation dialog remains a separate user-side confirmation.

References: OpenAI authentication documentation at `https://developers.openai.com/plugins/build/auth` and MCP authorization at `https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization` (checked 2026-09-17).
