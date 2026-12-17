# Term Relay

Shared browser terminals for one host. Start a shell, open it from another
computer, and keep working in the same process. Workspace and pane changes are
shared; each browser chooses which workspace and terminal to view.

Term Relay is an MIT-licensed fork of muxterm, starting at
`50cc66fecff745bcc8a5834e9c32f3f8b76e9f8a`. The upstream history and copyright
notice are preserved. The fork lives at
[carlos-sarmiento/term-relay](https://github.com/carlos-sarmiento/term-relay).

## Quick start

Try it locally without a proxy, using the isolated debug container (Docker and
Compose required). It runs with `--dev-no-auth`, so never expose it beyond
your own machine:

```sh
docker compose -f docker-compose.debug.yml up --build
# open http://localhost:18321
```

To run it for real, build the binary, put it behind a reverse proxy that does
the login, and tell Term Relay which headers that proxy sets:

```sh
make build
mkdir -p ~/.config/term-relay
cp deployment/term-relay.headers.example.yaml ~/.config/term-relay/config.yaml
# edit public_origin, trusted_proxy_ips, the header names and allowed_groups
./bin/term-relay sessiond &
./bin/term-relay serve --config ~/.config/term-relay/config.yaml
```

`auth_mode: headers` works with any forward-auth proxy that overwrites a user
header and a groups header on every request, such as Traefik, Caddy or nginx
forward auth in front of Authelia, authentik or oauth2-proxy. The header names
differ per proxy; [deployment/README.md](deployment/README.md) lists them,
along with the trust boundary, systemd user units and a Traefik example.

## What remains

- A separate PTY daemon that survives browser and web-server disconnects.
- Screen and scrollback replay when another browser attaches.
- Workspaces, named terminals, tabs, columns and a grid layout.
- Shared terminal dimensions: the browser you interact with controls the PTY
  size; other browsers follow that size. Small screens display one pane at a time.
- Normal login shells, without generated rcfiles or injected prompt hooks.
- Optional recovery of workspace structure and shell working directories after
  a daemon restart. Recovery opens **fresh shells**; it cannot resurrect a process
  after the daemon or host stops. It never automatically resumes an agent.

The fork removes Chief of Staff, Mission Control, MCP, agent orchestration,
session metadata collectors, AI providers, voice, file/PR applets, remote
provisioning, tunnel proxies, self-update, PAM/OAuth login, Amplifier bundles,
upstream installers, and upstream automation. It makes no application-initiated
outbound network calls. Commands you run in terminals retain normal host access.

## Build and check

Requires Linux, Go 1.25.0 or newer, Node 22.12+ (Node 24 recommended), and npm.
No PAM development headers are needed. `npm ci` disables lifecycle scripts.

```sh
make build
make check
make e2e  # requires Google Chrome and Python 3 for the test TUI
```

The binary is `bin/term-relay`. Assets are embedded into the binary. There is no
runtime dependency on Node, Python, an AI provider, or a browser driver.

Go tests cover terminal replay, PTYs, workspace operations and proxy security.
The browser test starts an isolated daemon and a temporary authenticated test
proxy, opens two browser contexts, and exercises typing, replay, reconnection,
layouts, renaming, workspace changes, the WebSocket CSRF token and a narrow
viewport. It does not use a real identity provider or proxy.

## Compact controls and appearance

The single toolbar holds terminal tabs, an inline rename button, a close button,
the new-terminal **+**, layout, connection status, and **Appearance** (⚙).
Select a workspace only by opening the URL with its `?workspace=` query
parameter. Without a workspace in the URL, the browser restores its last
workspace or opens **main** if none is saved, creating it if needed.
There are no separate page/pane headers, footer, outer terminal
gutters, or Disconnect button. The terminal text keeps its inner padding. Close
the browser tab to detach without stopping a shell.

Appearance settings change the font family, size (8–32 px), and theme for every
terminal in that browser. Settings persist through refresh/reconnection and
apply to new terminals, but do not force another computer to use the same
font size. **Hack Nerd Font Mono** is bundled, including its icon glyphs and
four real regular/bold/italic faces. Custom families must be installed on the
browser's computer; unavailable characters fall back to Hack. Fonts load from
Term Relay itself, never from a third-party font server.

**Kitty dark** uses Kitty dark colors and complete ANSI palette.
**Ayu light** matches the [Ayu VS Code extension's Light theme](https://github.com/ayu-theme/vscode-ayu/blob/444ef92911cb75c3933c8003e3a7c79b6b6c914f/ayu-light.json),
including its terminal background, foreground, all 16 ANSI colors, and VS Code's
cursor and selection defaults. The application uses its gray surfaces and orange
accents. Ayu light is the default for the browser and new workspaces; saved
theme choices are preserved. **Reset** also restores Ayu light.
Changing appearance never restarts terminal processes. Font changes refit the
active terminal using the same shared-sizing rules as typing or focusing it.

## Versioning and releases

[VERSION](VERSION) is the single source of truth for binary releases. It uses
`YYYY.MM.DD` (zero-padded), with `.1`, `.2`, etc. for additional releases on the
same day. For example: `2026.09.08`, `2026.09.08.1`, then `2026.09.09`.
Commit an explicit version bump with the release changes; CI never derives a
version from its clock. `term-relay version` reports the built-in version.
The private frontend package's npm version is not a release version.

Tags and release names use `vYYYY.MM.DD[.N]`. These are standalone
application releases, not Go module versions; install a binary archive or
build a checkout instead of using `go install ...@version`.
`make release` builds Linux amd64/arm64 archives plus `SHA256SUMS` in
`dist/` locally; archives include the binary, licenses and deployment examples.
GitHub Actions runs `make check` and the secret scan on pushes to `main` and
on pull requests.

## Run behind a forward-auth proxy

See [deployment/README.md](deployment/README.md). Term Relay does no login of
its own. A reverse proxy authenticates the browser and forwards the user's
identity in headers. Term Relay only accepts requests whose socket peer is one
of the explicitly configured proxy IPs, then requires a verified identity and
membership in one of `allowed_groups`. It does not check the request Host: the
proxy has already routed on it, so an alias or internal name gets the same
answer. It does not pin or read client certificates; add mutual TLS at the
proxy if you want it.

Two identity contracts are supported (`auth_mode`):

- `headers`: one user header and one groups header with names you choose.
  This fits oauth2-proxy, Authelia, authentik and similar proxies.
- `gateway` (the default): a stricter `X-Auth-*` contract with an issuer and a
  login-session ID, documented in deployment/README.md. WebSocket CSRF tokens
  are then bound to the login session as well as the user.

Configuration is YAML. TOML is no longer read: `serve` refuses a `.toml` path,
and unknown keys such as the retired `allowed_users` and
`allowed_client_certificate_sha256` are errors. Configure
[deployment/term-relay.headers.example.yaml](deployment/term-relay.headers.example.yaml)
or [deployment/term-relay.example.yaml](deployment/term-relay.example.yaml), then
run two independent processes as an unprivileged user (the one whose shells
you want):

```sh
./bin/term-relay sessiond
./bin/term-relay serve --config /path/to/term-relay.yaml
```

Both use `$XDG_RUNTIME_DIR/term-relay/sessiond.sock`, falling back to a private
`/tmp/term-relay-<uid>/` directory. To enable recovery, pass
`--state /path/to/private/recovery.json` to `sessiond`.

Do not run as root. The shell runs as the daemon's user and can access that
user's files and credentials. All allowed web identities share that same OS
account and all terminals; this is not a multi-tenant service.

The web service fails closed if authentication settings are missing. There is
no `--no-auth`, localhost exemption or direct-login route. The backend must only
be reachable through the configured proxy; use a firewall and an exact
proxy address. An optional proxy-injected secret provides another check.

WebSockets require the exact configured Origin and a CSRF token bound to the
user (and, in gateway mode, the login session); the UI fetches a fresh token
before each connection.
Healthy connections have no application-imposed lifetime limit; ping/pong
checks detect broken connections, and the UI reconnects after genuine transport
or service interruptions without restarting shells. Revocation depends on
the proxy's session policy; removing an IdP session or group membership does
not close an already accepted WebSocket. Closing the browser tab detaches it;
it does not log out of the identity provider.

Browser terminal output cannot read or write the clipboard. Normal browser
selection/copy/paste remains available. Ctrl+V, Ctrl+Shift+V, Alt+V, and Cmd+V
paste through the browser rather than requesting a clipboard on the terminal
host. The browser must allow clipboard access for keyboard paste; its Paste menu
can also deliver text or files directly.

Paste images/files or drop files onto a terminal to upload them and insert
quoted paths without submitting input. Codex recognizes pasted image paths as
attachments when image input is enabled. Other files arrive as paths for the
active application to use. Uploads are stored in a private directory beside the
session daemon socket, with a 20 MiB per-file limit and limits of 256 MiB and
1024 files per daemon lifetime. Completed files survive browser reconnects and
are deleted on graceful daemon shutdown; interrupted transfers are deleted on
cancellation or disconnect. After a daemon crash, leftover `uploads-*`
directories can be removed once their files are no longer needed. Paths refer to
the daemon's filesystem. Programs reached through a nested SSH session or a
separate container need their own file transfer.

Terminal names render as text.

## Scope and maintenance

The frontend is intentionally small and has been rebuilt around the retained
daemon protocol. Upstream drag-and-drop docking, mobile native apps, and service
installers are outside this fork's scope.

Treat upstream changes as individually reviewed patches.

## Security and licence

Report vulnerabilities as described in [SECURITY.md](SECURITY.md). Term Relay
is MIT-licensed; see [LICENSE](LICENSE). The bundled Hack Nerd Font licences are
in `web/public/assets/licenses/`.
