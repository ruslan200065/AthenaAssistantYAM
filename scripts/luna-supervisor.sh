#!/bin/sh
# Install as /etc/init.d/S99zluna-supervisor after Luna and Quasar.
set -eu
script=/etc/init.d/S99zluna-supervisor
pidfile=/var/run/athena-luna-supervisor.pid

supervisor_pid() {
    [ -r "$pidfile" ] || return 1
    pid=$(cat "$pidfile")
    case "$pid" in ''|*[!0-9]*) return 1 ;; esac
    [ -r "/proc/$pid/cmdline" ] || return 1
    tr '\000' '\n' < "/proc/$pid/cmdline" | grep -Fxq "$script" || return 1
    printf '%s\n' "$pid"
}

case "${1:-start}" in
    start)
        supervisor_pid >/dev/null && exit 0
        start-stop-daemon --start --background --make-pidfile --pidfile "$pidfile" \
            --startas /bin/sh -- "$script" run
        ;;
    stop)
        if pid=$(supervisor_pid); then kill "$pid" 2>/dev/null || true; fi
        ;;
    run)
        trap 'exit 0' TERM INT
        while :; do
            if [ -x /data/quazar/luna/bin/luna ] && ! pidof luna >/dev/null 2>&1; then
                logger -t athena-luna-supervisor "Luna absent, starting via its init script" || true
                /etc/init.d/S99luna start || true
            fi
            sleep 15
        done
        ;;
    *) exit 2 ;;
esac
