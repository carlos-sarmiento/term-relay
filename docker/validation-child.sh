#!/bin/sh
# Test double mounted over the binary only in disposable supervision tests.
role=$1
printf '%s ready %s\n' "$role" "$$"
if [ "${IGNORE_CHILD:-}" = "$role" ]; then
    trap '' TERM INT
else
    trap 'printf "%s TERM\n" "$role"; exit 0' TERM
    trap 'printf "%s INT\n" "$role"; exit 0' INT
fi
if [ "${FAIL_CHILD:-}" = "$role" ]; then
    sleep 0.2
    exit 7
fi
mkfifo "/tmp/validation-$role"
exec 3<>"/tmp/validation-$role"
# ash's timed read creates no subprocess, including in the TERM-ignoring case.
while :; do read -r -t 0.1 line <&3 || true; done
