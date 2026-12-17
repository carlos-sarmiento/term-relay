# Security policy

Term Relay gives a browser a shell on the host, so a flaw in its trust
boundary is serious. Please report it privately.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting on this repository
(**Security → Report a vulnerability**). Please do not open a public issue or
pull request for a security problem.

Include what you found, how to reproduce it, which version or commit you
tested, and the configuration involved (`auth_mode` and the proxy in front).
You should get an acknowledgement within a week.

## Scope

In scope: anything that lets a request reach a terminal without passing the
checks in [deployment/README.md](deployment/README.md#trust-boundary), such as
identity or group header handling, the trusted-proxy check, WebSocket Origin
and CSRF checks, and the session daemon's socket.

Out of scope: a proxy that forwards client-supplied identity headers or lets
other hosts reach the backend port, and the `dev_no_auth` debug mode, which
is unauthenticated by design.

## Supported versions

Only the latest release gets fixes.
