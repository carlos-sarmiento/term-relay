# Isolated debug image

The direct Compose URL is <http://localhost:18321>. The equivalent
<http://127.0.0.1:18321> and <http://term-relay-debug.localhost:18321> origins are
also allowed. This image deliberately runs with authentication disabled; keep
its published port bound to loopback and use it only for isolated development.

The optional Traefik URL is <http://term-relay-debug.localhost> on HTTP port 80.
It requires an existing Traefik instance with a `web` entrypoint and access to
the `term-relay-debug` Docker network. Compose does not connect Traefik to that
network. Do not change live proxy networking just to validate the image.

`dev_origins` contains exact origins, including scheme and port, and is consulted
only with `dev_no_auth`. Production identity and proxy checks still apply in
authenticated mode. WebSockets still need the CSRF token from `/api/session`,
which the UI fetches automatically. For a disposable ephemeral port, mount a
temporary YAML config with that exact origin; arbitrary origins remain rejected.

The image includes its debug config, `docker/debug.yaml`; Compose mounts the
checkout's copy for development. PID 1 supervises both services, forwards
shutdown to both, waits up to five seconds before forced termination, and
reaps them. Either service exiting ends the container with a failure status.
A TERM shutdown exits 143.

Runtime recovery data lives at `/var/lib/term-relay/recovery.json`; the daemon
socket lives under `/tmp/term-relay`. Recovery creates fresh shells after a
restart. The writable data directory supports the default `1000:1000` identity
and arbitrary nonzero UID/GID overrides. Bind-mounted data directories must
already permit the chosen identity to write.

`Dockerfile.debug.dockerignore` excludes host dependencies and generated output; the image builds the frontend using its locked `npm ci`
installation. No deployment or persistent stack is needed for validation.

## Disposable validation

From the repository root, with Docker and the existing web test dependencies
and Playwright browser available:

```sh
docker compose -f docker-compose.debug.yml config --quiet
sh -n docker/debug-entrypoint.sh
go test ./internal/server
go test -race ./internal/server
node docker/validate-debug-build.mjs term-relay-delivery-validation:local
node docker/validate-debug.mjs term-relay-delivery-validation:local
docker image rm term-relay-delivery-validation:local
```

Choose an unused disposable image tag. The build validator retains that image
for the runtime validator and removes its own stage images and host sentinel.
The runtime validator creates explicitly named containers, publishes only
loopback ephemeral ports, and removes its containers and temporary configs.
It starts one browser process, sequentially tests both identities, and makes
no changes to Compose stacks or proxy networks. Run other browser suites only
after it exits.

The runtime checks cover real origin upgrades, CSRF token refusals, terminal
and recovery writes, reconnect input modes, recovered cwd titles through
OSC133 D, and failure of each real service. Separate process doubles verify
TERM delivery, exit status, shutdown duration, forced cleanup, and child
reaping in a surviving process namespace. Testing the proxy Origin header does
not exercise Traefik routing.
