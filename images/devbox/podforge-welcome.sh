#!/bin/sh
# podforge-welcome: control the placeholder web page on the workspace's HTTP port.
#
#   podforge-welcome status   is the placeholder running?
#   podforge-welcome stop     stop it so your own service can use the port
set -eu
run_dir="${PODFORGE_RUN_DIR:-/run/podforge}"
pidfile="${run_dir}/welcome.pid"
port="${PODFORGE_HTTP_PORT:-8080}"

running() {
  [ -s "$pidfile" ] && kill -0 "$(cat "$pidfile")" 2>/dev/null
}

case "${1:-status}" in
  status)
    if running; then
      echo "welcome page is running on port ${port} (pid $(cat "$pidfile"))"
    else
      echo "welcome page is not running; port ${port} is free for your service"
    fi
    ;;
  stop)
    if running; then
      kill "$(cat "$pidfile")"
      rm -f "$pidfile"
      echo "stopped; port ${port} is free until the pod restarts"
    else
      echo "welcome page is not running"
    fi
    ;;
  *)
    echo "usage: podforge-welcome [status|stop]" >&2
    exit 2
    ;;
esac
