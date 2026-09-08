#!/bin/sh
set -eu

/usr/local/bin/term-relay sessiond --socket /tmp/term-relay/sessiond.sock &
sessiond_pid=$!
trap 'kill "$sessiond_pid" 2>/dev/null || true; wait "$sessiond_pid" 2>/dev/null || true' EXIT INT TERM
exec /usr/local/bin/term-relay serve --config /etc/term-relay/debug.toml --dev-no-auth
