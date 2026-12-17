#!/bin/sh
# stdin carries the ARM64 helper followed by keepalives, never live video.
set -eu
peer=${SSH_CONNECTION%% *}
case "$peer" in
    192.168.3.*) ;;
    *) echo "Connect via the VRX USB network" >&2; exit 1 ;;
esac
test "$(uname -m)" = aarch64 || { echo "Expected an ARM64 VRX" >&2; exit 1; }
work=$(mktemp -d /tmp/vrx-rtp.XXXXXX)
trap 'rm -f "$work/rtp"; rmdir "$work"' EXIT
trap 'exit 1' HUP INT TERM
head -c "$1" > "$work/rtp"
test "$(wc -c < "$work/rtp")" -eq "$1"
chmod 700 "$work/rtp"
port=$2
shift 2
if [ "$port" != 0 ]; then
    echo "VRX RTP destination $peer:$port" >&2
    set -- "$@" -dest "$peer:$port"
fi
"$work/rtp" "$@"
if [ "$port" = 0 ]; then
    # Optional receiver-side reference. Do not restart or reconfigure kestrel.
    for log in /tmp/kestrel-gnd.log /var/log/kestrel-gnd.log; do
        if [ -r "$log" ]; then
            tail -n 300 "$log" | grep 'PROF AU ' | tail -n 4 | sed 's/^/Receiver log (may predate probe): /' >&2
            break
        fi
    done
fi
