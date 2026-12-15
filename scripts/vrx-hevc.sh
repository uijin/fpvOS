# Run on the VRX via SSH by vrx-hevc.py. stdout is binary video only.
set -eu
umask 077
cd /tmp
pidof kestrel-gnd >/dev/null || { echo 'kestrel-gnd is not running' >&2; exit 1; }
strings /usr/bin/kestrel-gnd | grep -qF /tmp/vdump.req || {
    echo 'This kestrel-gnd lacks on-demand video capture' >&2
    exit 1
}
hdmi=/sys/class/drm/card0-HDMI-A-1/status
if [ "$(cat "$hdmi")" = disconnected ]; then
    echo 'Enabling virtual HDMI for this boot' >&2
    echo on > "$hdmi"
fi

# The firmware owns these fixed names. Never replace another capture.
mkdir vrx-hevc.lock || { echo 'Another capture may be running' >&2; exit 1; }
for file in vdump.bin vdump.ps vdump.req; do
    if [ -e "$file" ] || [ -L "$file" ]; then
        echo "Existing /tmp/$file, leaving it untouched" >&2
        rmdir vrx-hevc.lock
        exit 1
    fi
done
trap 'rm -f vdump.req vdump.bin vdump.ps vrx-hevc.lock/request; rmdir vrx-hevc.lock' EXIT
trap 'exit 1' HUP INT TERM PIPE

# Use regular tmpfs files. A FIFO can stall kestrel's video thread if the
# player pauses. A request closes the previous file before opening the next.
# Keep reading the old inode through fd 3 until its successor has data.
echo 'Waiting for video from the Air Unit...' >&2
first=yes
while :; do
    # Each dump stops at 64 MiB or the requested duration, whichever comes first.
    free_kb=$(df -k /tmp | awk 'END {print $4}')
    [ "$free_kb" -ge 70000 ] || { echo 'Not enough free space on /tmp' >&2; exit 1; }
    echo 6 > vrx-hevc.lock/request
    mv vrx-hevc.lock/request vdump.req
    tries=0
    while [ ! -s vdump.bin ] || [ -e vdump.req ]; do
        if [ "$first" = no ]; then cat <&3; fi
        tries=$((tries + 1))
        if [ "$tries" -ge 2000 ]; then
            echo 'No video. Check the Air Unit link and HDMI status.' >&2
            exit 1
        fi
        usleep 5000
    done
    if [ "$first" = yes ]; then
        # Cached VPS/SPS/PPS for a viewer joining mid-stream.
        cat vdump.ps
        first=no
    else
        cat <&3
    fi
    exec 3<vdump.bin
    # The writer continues on the open inode. Closing fd 3 on rotation
    # releases it without truncating any bytes the reader has yet to see.
    rm vdump.bin
    read -r uptime rest < /proc/uptime
    until_s=$((${uptime%.*} + 3))
    while :; do
        cat <&3
        usleep 5000
        read -r uptime rest < /proc/uptime
        [ "${uptime%.*}" -lt "$until_s" ] || break
    done
done
