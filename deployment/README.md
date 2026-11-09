# Traefik deployment

A typical deployment uses this chain:

```text
Browser → Traefik (mutual TLS + forward-auth@file + passTLSClientCert)
        → Term Relay web → private Unix socket → PTYs
```

- Traefik's `term-relay-mtls` TLS options require a browser client certificate
  verified against your client CA root.
- `forward-auth@file` requires an OIDC login through the forward-auth
  service. Traefik strips client copies of the managed `X-Auth-*` identity
  headers at its entrypoint and inserts the gateway's values.
- A `passTLSClientCert` middleware placed **after** the gateway attaches the
  verified certificate from this TLS connection as
  `X-Forwarded-Tls-Client-Cert`. The gateway replaces client certificate
  headers, so the order matters.

## Configuration

Configuration is a single YAML document; see
[term-relay.example.yaml](term-relay.example.yaml). Unknown keys are errors, and
`serve` refuses a `.toml` path. The keys are:

| Key                                 | Meaning                                               |
| ----------------------------------- | ----------------------------------------------------- |
| `listen`                            | Backend address; defaults to `127.0.0.1:8321`.        |
| `public_origin`                     | Exact HTTPS origin; the only WebSocket Origin.        |
| `trusted_proxy_ips`                 | Exact TCP peer addresses of Traefik. Required.        |
| `issuer`                            | Exact `X-Auth-Issuer` for humans. Required.           |
| `allowed_groups`                    | IdP groups admitted. Empty admits nobody.             |
| `allowed_client_certificate_sha256` | Pinned client-certificate fingerprints. Required.     |
| `proxy_token_file`                  | Optional secret Traefik injects after authentication. |
| `session_socket`                    | Daemon socket; defaults under `$XDG_RUNTIME_DIR`.     |
| `dev_origins`, `dev_no_auth`        | Isolated debug image only.                            |

For example:

```yaml
listen: 192.0.2.1:8321
public_origin: https://term-relay.example.test
trusted_proxy_ips: [192.0.2.2]
issuer: https://id.example.test
allowed_groups: [admins]
allowed_client_certificate_sha256:
  - "<SHA-256 fingerprint of the browser client certificate>"
```

The binary that reads YAML cannot read the old TOML file, and older binaries
cannot read YAML. Install the new release, the YAML file and a unit whose
`--config` names the YAML file in the same deployment, then restart only
`term-relay-web`.

## Native host process

Run the daemon as the user whose shells you want, so it opens that user's actual shells
and environment. A containerized daemon would open container shells unless you
explicitly arranged a different architecture. Do not give a container the Docker
socket or privileged host access just to reach host terminals.

1. Install a release binary, or build with `make build`, as
   `/usr/local/bin/term-relay` or in the user's `.local/bin`.
2. Copy `term-relay.example.yaml` to a private configuration file, such as the
   user's `.config/term-relay/config.yaml`. Set the actual public HTTPS origin,
   issuer, allowed groups and client-certificate fingerprint.
3. Verify the source IP of the Traefik hop that reaches the native backend.
   Configure only that exact address. Keep port 8321 restricted to that peer
   in the host firewall; do not expose it to the LAN or Internet generally.
4. Install the two example units as **user units**. Enable them separately.
   Restarting `term-relay-web` must not restart `term-relay-sessiond`.
   The daemon's cgroup owns the shells, so stopping the daemon ends them.
5. Add a Traefik file-provider route based on `traefik.example.yml`. Attach the
   middlewares to the whole router, including `/ws`, `/api/session`, `/assets/`
   and `/api/health`. There are no unauthenticated route exceptions.
6. Add the intended DNS entry, and back up the configuration and recovery
   files. The
   recovery file stores directories and names, not transcripts or commands.

The examples are for a native service and do not build or publish a container.
No new OS account is needed.

## Trust boundary

Term Relay checks every request in this order:

1. The direct TCP peer, from `RemoteAddr`, is an exact `trusted_proxy_ips`
   entry. It never obtains that from `X-Forwarded-For`, `X-Real-IP` or other
   proxy headers. With `proxy_token_file`, `X-Term-Relay-Proxy-Token` must also
   match.
2. The Host is exactly the `public_origin` host.
3. Exactly one each of `X-Auth-Kind: human`, `X-Auth-Issuer` equal to `issuer`,
   a nonempty `X-Auth-Subject` and a nonempty `X-Auth-Session`.
4. Exactly one well-formed `X-Auth-Groups` (comma-separated, no spaces, each
   name matching `^[A-Za-z0-9._:-]{1,64}$`, no repeats, at most 32) that
   contains a group from `allowed_groups`, matched exactly and case-sensitively.
5. Exactly one `X-Forwarded-Tls-Client-Cert` whose leaf certificate matches an
   allowed SHA-256 fingerprint.

Failures of steps 1 to 4, including a missing or malformed group header, get
401. A well-formed group list without an allowed group gets 403
(`group_not_allowed`), as does a missing or unknown client certificate.
`X-Forwarded-User` and `X-Auth-Email` are ignored for authorization. Logs name
the human as `human:<subject>`, with the decoded `X-Auth-Name` as a label.

These headers are only proof because Traefik replaces them. A router that omits
the gateway middleware or `passTLSClientCert`, or a host that lets other peers
reach the backend, breaks the boundary even if the application still sees a
trusted proxy IP.

For additional protection, configure `proxy_token_file` and make Traefik
overwrite `X-Term-Relay-Proxy-Token` with the same value after authentication.
Keep that token in an encrypted secret store and private rendered files. Never put
it in browser JavaScript, URLs or committed configuration. Do not log it.

## Browser writes

Every HTTP route is GET or HEAD; the only state-changing channel is the
WebSocket at `/ws`. Opening it requires:

- exactly one Origin equal to `public_origin`; missing, `null`, cross-site and
  sibling-domain Origins are rejected;
- no cross-site Fetch Metadata (`Sec-Fetch-Site` other than `same-origin`,
  when sent);
- a `Sec-WebSocket-Protocol` offer of exactly `term-relay.v1` and one
  `csrf.<token>` entry holding a valid token, and nothing else;
- no query string. The token never travels in the URL, because Traefik's
  access log records request paths with query strings.

The server selects and echoes only `term-relay.v1`, never the token. The UI
fetches a token from GET `/api/session` right before each connection attempt
and opens `new WebSocket(url, ['term-relay.v1', 'csrf.<token>'])`. That
endpoint passes the same checks as every other route. The token is base64url
of an expiry (Unix seconds) and
HMAC-SHA256(key, origin | issuer | subject | session | expiry), valid for one
hour. The key is 32 random bytes generated at process start and never logged
or stored, so restarting `term-relay-web` invalidates all tokens and the UI
fetches a new one. A token from another gateway login session, even for the
same human, is refused. The server verifies the token in constant time before
the WebSocket upgrade, so no daemon connection is made and no browser input is
read without it. Responses use `Cache-Control: no-store`.

Healthy WebSockets have no application-imposed lifetime limit. Ping/pong checks
detect broken connections, and the UI reconnects through the gateway with a new
token and replays the current terminal after genuine transport or service
interruptions. Login, revocation and group refresh belong to the gateway;
ending an identity-provider session does not terminate an established socket.

For isolated browser development the server also accepts an HTTP loopback
`public_origin`, while retaining all proxy, identity, Origin and token checks.
The test fixture uses random per-run credentials and is not a deployment
example.
