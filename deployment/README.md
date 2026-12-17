# Deploying Term Relay

Term Relay does no login of its own. Put it behind a reverse proxy that
authenticates the browser and forwards the user's identity in request headers:

```text
Browser → reverse proxy (TLS, login, optional mutual TLS)
        → Term Relay web → private Unix socket → PTYs
```

The proxy must be the only route to the backend, and it must **overwrite** the
identity headers on every request, so a browser can never supply them. Most
forward-auth setups do this: oauth2-proxy, Authelia, authentik, or Traefik,
Caddy or nginx `auth_request` in front of one of them.

## Configuration

Configuration is a single YAML document. Start from
[term-relay.headers.example.yaml](term-relay.headers.example.yaml) for a
generic forward-auth proxy, or [term-relay.example.yaml](term-relay.example.yaml)
for the stricter gateway contract. Unknown keys are errors, and `serve`
refuses a `.toml` path. The keys are:

| Key                          | Meaning                                                      |
| ---------------------------- | ------------------------------------------------------------ |
| `listen`                     | Backend address; defaults to `127.0.0.1:8321`.               |
| `public_origin`              | Exact HTTPS origin; the only WebSocket Origin.               |
| `trusted_proxy_ips`          | Exact TCP peer addresses of the proxy. Required.             |
| `auth_mode`                  | `headers` or `gateway` (default). See the trust boundary.    |
| `user_header`                | `headers` mode: header with the signed-in user. Required.    |
| `groups_header`              | `headers` mode: header with the user's groups. Required.     |
| `groups_separator`           | `headers` mode: one character between groups; default `,`.   |
| `name_header`                | `headers` mode: optional display name, for logs only.        |
| `issuer`                     | `gateway` mode: exact `X-Auth-Issuer`. Required.             |
| `allowed_groups`             | Groups admitted, case-sensitive. Empty admits nobody.        |
| `proxy_token_file`           | Optional secret the proxy injects after authentication.      |
| `session_socket`             | Daemon socket; defaults under `$XDG_RUNTIME_DIR`.            |
| `dev_origins`, `dev_no_auth` | Isolated debug image only.                                   |

Settings of the other mode are refused, so a half-converted file fails at
startup. The header names depend on the proxy:

| Proxy and mode                        | `user_header`          | `groups_header`         | Separator |
| ------------------------------------- | ---------------------- | ----------------------- | --------- |
| Authelia, forward auth                | `Remote-User`          | `Remote-Groups`         | `,`       |
| authentik proxy outpost, forward auth | `X-authentik-username` | `X-authentik-groups`    | `\|`      |
| oauth2-proxy, forward auth (1)        | `X-Auth-Request-User`  | `X-Auth-Request-Groups` | `,`       |
| oauth2-proxy, reverse proxy (2)       | `X-Forwarded-User`     | `X-Forwarded-Groups`    | `,`       |

(1) with `--set-xauthrequest`. (2) with `--pass-user-headers`.

Check the names against your proxy's version. oauth2-proxy sends groups only
when its provider's groups claim is configured. When oauth2-proxy is itself the
reverse proxy, `trusted_proxy_ips` is oauth2-proxy's address. Optional
display-name headers are `Remote-Name` (Authelia), `X-authentik-name`
(authentik) and `X-Auth-Request-Preferred-Username` or `X-Forwarded-Preferred-Username`
(oauth2-proxy). For authentik set `groups_separator: "|"`. An example for
Authelia:

```yaml
listen: 192.0.2.1:8321
public_origin: https://term-relay.example.test
trusted_proxy_ips: [192.0.2.2]
auth_mode: headers
user_header: Remote-User
groups_header: Remote-Groups
name_header: Remote-Name
allowed_groups: [admins]
```

## Native host process

Run the daemon as the user whose shells you want, so it opens that user's
actual shells and environment. A containerized daemon would open container
shells. Do not give a container the Docker socket or privileged host access
just to reach host terminals.

1. Install a release binary, or build with `make build`, as
   `/usr/local/bin/term-relay` or in the user's `.local/bin`.
2. Copy an example configuration to a private file, such as
   `~/.config/term-relay/config.yaml`. Set the public HTTPS origin, the
   identity headers and the allowed groups.
3. Verify the source IP of the proxy hop that reaches the backend. Configure
   only that exact address. Keep port 8321 restricted to that peer in the host
   firewall; do not expose it to the LAN or Internet generally.
4. Install the two example units as **user units**
   (`~/.config/systemd/user/`). Enable them separately. Restarting
   `term-relay-web` must not restart `term-relay-sessiond`. The daemon's cgroup
   owns the shells, so stopping the daemon ends them. User units stop when
   the user's last session ends; run `loginctl enable-linger` for that user
   to keep them running. The units expect the binary in `~/.local/bin`; edit
   `ExecStart` if you installed it elsewhere.
5. Route the proxy to the backend with authentication on the whole host,
   including `/ws`, `/api/session`, `/assets/` and `/api/health`. There are no
   unauthenticated route exceptions. [traefik.example.yml](traefik.example.yml)
   is a Traefik file-provider example with a forwardAuth middleware and an
   optional mutual-TLS block. List every configured identity header in the
   middleware's `authResponseHeaders`.
6. Back up the configuration and recovery files. The recovery file stores
   directories and names, not transcripts or commands.

The examples are for a native service and do not build or publish a container.
No new OS account is needed.

## Trust boundary

Term Relay checks every request in this order:

1. The direct TCP peer, from `RemoteAddr`, is an exact `trusted_proxy_ips`
   entry. It never obtains that from `X-Forwarded-For`, `X-Real-IP` or other
   proxy headers. With `proxy_token_file`, `X-Term-Relay-Proxy-Token` must also
   match. A zoned peer is refused; an IPv4-mapped peer is compared as IPv4.
   The request Host is not checked: the proxy has already routed on it.
2. A verified identity, by `auth_mode`:
   - `headers`: exactly one nonempty `user_header` (at most 256 bytes of
     UTF-8, no control characters).
   - `gateway`: exactly one each of `X-Auth-Kind: human`, `X-Auth-Issuer`
     equal to `issuer`, a nonempty `X-Auth-Subject` and a nonempty
     `X-Auth-Session`.
3. A well-formed groups header containing a group from `allowed_groups`,
   matched exactly and case-sensitively:
   - `headers`: at most one `groups_header`, split on `groups_separator`;
     entries are trimmed and empty ones skipped; at most 256 groups and 8 KiB.
     A missing header is an empty list.
   - `gateway`: exactly one `X-Auth-Groups` (comma-separated, no spaces, each
     name matching `^[A-Za-z0-9._:-]{1,64}$`, no repeats, at most 32).

Failures of steps 1 to 3, including a malformed group header, get 401. A
well-formed group list without an allowed group gets 403
(`group_not_allowed`). Only the configured headers count: in `headers` mode
the `X-Auth-*` headers are ignored, and in `gateway` mode `X-Forwarded-User`
and `X-Auth-Email` are. Logs name the human as `human:<subject>`, with the
display name (`X-Auth-Name` or `name_header`) as a label.

These headers are only proof because the proxy replaces them. **The proxy
must remove each configured header (user, groups, name) from the client's
request even when it has no value to set.** Otherwise a signed-in user without
groups could send their own groups header. Traefik's forwardAuth does this for
every header listed in `authResponseHeaders`; check Caddy, nginx and custom
setups explicitly. A route that
skips authentication, or a host that lets other peers reach the backend,
breaks the boundary even if the application still sees a trusted proxy IP.

For additional protection, configure `proxy_token_file` and make the proxy
overwrite `X-Term-Relay-Proxy-Token` with the same value after authentication.
Keep that token in an encrypted secret store and private rendered files. Never
put it in browser JavaScript, URLs or committed configuration. Do not log it.

## Browser writes

Every HTTP route is GET or HEAD; the only state-changing channel is the
WebSocket at `/ws`. Opening it requires:

- exactly one Origin equal to `public_origin`; missing, `null`, cross-site and
  sibling-domain Origins are rejected;
- no cross-site Fetch Metadata (`Sec-Fetch-Site` other than `same-origin`,
  when sent);
- a `Sec-WebSocket-Protocol` offer of exactly `term-relay.v1` and one
  `csrf.<token>` entry holding a valid token, and nothing else;
- no query string. The token never travels in the URL, because proxy
  access logs record request paths with query strings.

The server selects and echoes only `term-relay.v1`, never the token. The UI
fetches a token from GET `/api/session` right before each connection attempt
and opens `new WebSocket(url, ['term-relay.v1', 'csrf.<token>'])`. That
endpoint passes the same checks as every other route. The token is base64url
of an expiry (Unix seconds) and
HMAC-SHA256(key, mode | origin | issuer | subject | session | expiry), valid
for one hour; `issuer` and `session` are empty in `headers` mode. The key is
32 random bytes generated at process start and never logged or stored, so
restarting `term-relay-web` invalidates all tokens and the UI fetches a new
one. A token for another user is refused; in `gateway` mode so is a token
from another login session of the same human. The server verifies the token in
constant time before the WebSocket upgrade, so no daemon connection is made
and no browser input is read without it. Responses use `Cache-Control: no-store`.

Healthy WebSockets have no application-imposed lifetime limit. Ping/pong checks
detect broken connections, and the UI reconnects through the proxy with a new
token and replays the current terminal after genuine transport or service
interruptions. Login, revocation and group refresh belong to the proxy;
ending an identity-provider session does not terminate an established socket.

For isolated browser development the server also accepts an HTTP loopback
`public_origin`, while retaining all proxy, identity, Origin and token checks.
The test fixture uses random per-run credentials and is not a deployment
example.
