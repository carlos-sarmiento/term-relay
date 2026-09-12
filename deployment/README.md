# Traefik deployment

A typical deployment uses this chain:

```text
Browser → Traefik (TLS + forward-auth@file) → Term Relay web → private Unix socket → PTYs
                       │
                       └→ forward-auth service → identity provider
```

The forward-auth middleware copies `X-Forwarded-User` and
`X-Forwarded-Displayname` from the authentication response. Term Relay trusts
only the proxy's fixed peer address, not every container on the Docker bridge.

## Native host process

Run the daemon as the user whose shells you want, so it opens that user's actual shells
and environment. A containerized daemon would open container shells unless you
explicitly arranged a different architecture. Do not give a container the Docker
socket or privileged host access just to reach host terminals.

1. Build with `make build` and place the binary in the user's `.local/bin`.
2. Copy `term-relay.example.toml` to the user's `.config/term-relay/config.toml`.
   Set the actual public HTTPS origin and your exact identity provider email.
3. Verify the source IP of the Traefik hop that reaches the native backend.
   Configure only that exact address. Keep port 8321 restricted to that peer
   in the host firewall; do not expose it to the LAN or Internet generally.
4. Install the two example units as **user units**. Enable them separately.
   Restarting `term-relay-web` must not restart `term-relay-sessiond`.
   The daemon's cgroup owns the shells, so stopping the daemon ends them.
5. Add a Traefik file-provider route based on `traefik.example.yml`. Attach
   `forward-auth@file` to the whole router, including `/ws`, `/assets/` and
   `/api/health`. There are no unauthenticated route exceptions.
6. Add the intended DNS entry, and back up the configuration and recovery
   files. The recovery file stores directories and
   names, not transcripts or commands.

For Docker label routing the middleware is the same:

```yaml
traefik.http.routers.term-relay.middlewares: forward-auth@file
```

The examples are for a native service and do not build or publish a container.
The actual deployment hostname, owner identity and backend network address must
be supplied before deployment. No new OS account is needed.

## Trust boundary

Term Relay validates the direct TCP peer using `RemoteAddr`. It never obtains
that identity from `X-Forwarded-For`, `X-Real-IP` or arbitrary proxy headers.
It then requires an exact allowed `X-Forwarded-User`, client-certificate SHA-256
fingerprint, and configured Host. Traefik must require and verify the browser
client certificate, and its `passTLSClientCert` middleware must overwrite
`X-Forwarded-Tls-Client-Cert` with the certificate from the TLS connection. The
forward-auth middleware must likewise overwrite client-supplied identity headers
with its authentication response. A router that omits either middleware breaks
that trust boundary, even if the application still sees a trusted proxy IP.

For additional protection, configure `proxy_token_file` and make Traefik
overwrite `X-Term-Relay-Proxy-Token` with the same value after authentication.
Keep that token in an encrypted secret store and private rendered files. Never put
it in browser JavaScript, URLs or committed configuration. Do not log it.

Term Relay checks WebSocket Origin independently of authentication. Only the
exact `public_origin` is accepted; missing, `null`, cross-site and sibling-domain
Origins are rejected. The UI has no state-changing HTTP API. Static content and
API responses use `Cache-Control: no-store`; there is no service worker.

Healthy WebSockets have no application-imposed lifetime limit. Ping/pong checks
detect broken connections, and the UI reconnects through forward-auth and
replays the current terminal after genuine transport or service interruptions.
The actual login and revocation policy belongs to the forward-auth service;
ending an identity-provider session does not terminate an established socket.

For isolated browser development the server also accepts an HTTP loopback
`public_origin`, while retaining all proxy, identity and Origin checks. There is
no authentication-free development mode. The test fixture uses random per-run
credentials and is not a deployment example.
