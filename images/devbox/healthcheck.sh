#!/bin/sh
# podforge-healthcheck: succeeds while sshd is running.
#
# Used for the start-up, readiness and liveness probes. It checks the daemon's
# pid instead of opening a TCP connection, because every probe connection
# would otherwise leave a "connection closed" line in the sshd log.
pidfile="${PODFORGE_RUN_DIR:-/run/podforge}/ssh/sshd.pid"
pid="$(cat "$pidfile" 2>/dev/null)" || exit 1
[ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
