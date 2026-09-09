#!/bin/sh
set -eu

# Keep this shell as PID 1 to reap both services. Poll because BusyBox ash's
# wait -n with explicit PIDs does not reliably return on the first child exit.
sessiond_pid=
web_pid=
cleanup() {
    trap '' INT TERM
    for pid in $sessiond_pid $web_pid; do kill -TERM "$pid" 2>/dev/null || true; done
    # Bound shutdown even if one service stops responding to TERM.
    attempts=0
    while [ "$attempts" -lt 50 ]; do
        alive=0
        for pid in $sessiond_pid $web_pid; do
            if kill -0 "$pid" 2>/dev/null; then alive=1; fi
        done
        [ "$alive" -eq 0 ] && break
        sleep 0.1
        attempts=$((attempts + 1))
    done
    for pid in $sessiond_pid $web_pid; do kill -KILL "$pid" 2>/dev/null || true; done
    for pid in $sessiond_pid $web_pid; do wait "$pid" 2>/dev/null || true; done
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
/usr/local/bin/term-relay sessiond --socket /tmp/term-relay/sessiond.sock --state /var/lib/term-relay/recovery.json &
sessiond_pid=$!
/usr/local/bin/term-relay serve --config /etc/term-relay/debug.toml --dev-no-auth &
web_pid=$!
while :; do
    for pid in "$sessiond_pid" "$web_pid"; do
        if ! kill -0 "$pid" 2>/dev/null; then
            status=0
            wait "$pid" || status=$?
            # Even a successful required-service exit is unexpected.
            if [ "$status" -eq 0 ]; then status=1; fi
            exit "$status"
        fi
    done
    sleep 0.1
done
