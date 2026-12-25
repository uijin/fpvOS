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
if ! mkdir vrx-hevc.lock 2>/dev/null; then
    # A capture killed outright cannot tidy up: its lock and files stay. The
    # lock names the shell that made it. With that process gone they are
    # nobody's, and only then are they cleared.
    owner=$(cat vrx-hevc.lock/pid 2>/dev/null || true)
    case $owner in
    '' | *[!0-9]*)
        echo 'Another capture may be running: /tmp/vrx-hevc.lock exists and does not say whose it is.' >&2
        echo 'If none is running, remove /tmp/vrx-hevc.lock and any /tmp/vdump.* on the receiver.' >&2
        exit 1
        ;;
    esac
    if kill -0 "$owner" 2>/dev/null; then
        echo "Another capture is running on the receiver (process $owner)" >&2
        exit 1
    fi
    echo "Clearing what a capture that ended abnormally (process $owner) left in /tmp" >&2
    rm -f vdump.req vdump.bin vdump.ps vrx-hevc.lock/request vrx-hevc.lock/pid
    rmdir vrx-hevc.lock
    mkdir vrx-hevc.lock || { echo 'Another capture may be running' >&2; exit 1; }
fi
echo $$ > vrx-hevc.lock/pid
for file in vdump.bin vdump.ps vdump.req; do
    if [ -e "$file" ] || [ -L "$file" ]; then
        echo "Existing /tmp/$file, leaving it untouched" >&2
        rm -f vrx-hevc.lock/pid
        rmdir vrx-hevc.lock
        exit 1
    fi
done
trap 'rm -f vdump.req vdump.bin vdump.ps vrx-hevc.lock/request vrx-hevc.lock/pid; rmdir vrx-hevc.lock' EXIT
trap 'exit 1' HUP INT TERM PIPE

# Use regular tmpfs files. A FIFO can stall kestrel's video thread if the
# player pauses. A request closes the previous file before opening the next.
# Keep reading the old inode through fd 3 until its successor has data.
#
# cat and usleep take about 10 ms a round here, so data is seen up to that
# long after kestrel wrote it. vrx-rtp can pass itself as VRX_FOLLOW to read
# the open file every millisecond instead (-fine-poll, follow.go).
no_video() {
    if ! pidof kestrel-gnd >/dev/null; then
        echo 'No video: kestrel-gnd stopped during capture.' >&2
    elif [ -e vdump.req ]; then
        echo 'No video: kestrel-gnd did not consume /tmp/vdump.req.' >&2
    else
        echo 'No video: request consumed, but /tmp/vdump.bin is missing or empty.' >&2
    fi
    echo "HDMI: $(cat "$hdmi"); kestrel-gnd pid: $(pidof kestrel-gnd || true)" >&2
    for log in /tmp/kestrel-gnd.log /var/log/kestrel-gnd.log; do
        if [ -r "$log" ]; then
            tail -n 120 "$log" | grep -Ei 'pictures out in|ar8030:|hdmi|vdump|video silent|video dump' | tail -n 8 >&2
            break
        fi
    done
    exit 1
}
# Once video has come, its stopping is not the end: the Air Unit switched
# off for a battery change, or out of range. kestrel-gnd reconnects by
# itself and takes the pending request with the first video it reads, so
# wait with it for as long as it runs.
stopped=no
video_stopped() {
    pidof kestrel-gnd >/dev/null || no_video
    [ "$stopped" = yes ] || echo 'Video from the Air Unit stopped. Waiting for it to return. Ctrl+C ends the session.' >&2
    stopped=yes
}
video_back() {
    [ "$stopped" = no ] || echo 'Video from the Air Unit is back.' >&2
    stopped=no
}
echo 'Waiting for video from the Air Unit...' >&2
first=yes
waiting=no
while :; do
    # Each dump stops at 64 MiB or the requested duration, whichever comes first.
    free_kb=$(df -k /tmp | awk 'END {print $4}')
    [ "$free_kb" -ge 70000 ] || { echo 'Not enough free space on /tmp' >&2; exit 1; }
    echo 6 > vrx-hevc.lock/request
    mv vrx-hevc.lock/request vdump.req
    tries=0
    limit=2000
    if [ "$first" = no ] && [ -n "${VRX_FOLLOW:-}" ]; then
        # Keep following the old file until its successor has data: three
        # seconds a try (status 3), which is also how long kestrel-gnd lets
        # video be silent before it acts.
        while status=0; "$VRX_FOLLOW" follow rotated 3000 <&3 || status=$?; [ "$status" -eq 3 ]; do
            video_stopped
        done
        [ "$status" -eq 0 ] || exit 1
    fi
    read -r uptime rest < /proc/uptime
    asked_s=${uptime%.*}
    while [ ! -s vdump.bin ] || [ -e vdump.req ]; do
        if [ "$first" = no ]; then cat <&3; fi
        tries=$((tries + 1))
        # The receiver checks vdump.req only on a successful radio read.
        # Give the initial connection another window for a link handshake.
        if [ "$first" = no ]; then
            # A round takes about 10 ms here: look at the clock twice a second.
            if [ $((tries % 50)) -eq 0 ]; then
                read -r uptime rest < /proc/uptime
                [ "${uptime%.*}" -lt $((asked_s + 3)) ] || video_stopped
            fi
        elif [ "$tries" -eq 2000 ] && [ -e vdump.req ]; then
            echo 'Capture request still pending. Waiting for the receiver to resume video...' >&2
            limit=4000
        elif [ "$tries" -ge "$limit" ]; then
            # With the HUD going to a viewer (VRX_WAIT_START, set by vrx-rtp
            # for -osd-port) there is something to show without an air unit:
            # the idle screen and the menu, which the viewer's keys work. So
            # the start waits for video as a battery change does, for as long
            # as kestrel-gnd runs.
            [ -n "${VRX_WAIT_START:-}" ] || no_video
            pidof kestrel-gnd >/dev/null || no_video
            [ "$waiting" = yes ] || echo 'No video from the Air Unit yet. The HUD and the menu work meanwhile. Waiting for it. Ctrl+C ends the session.' >&2
            waiting=yes
            limit=$((tries + 500))
        fi
        usleep 5000
    done
    video_back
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
    if [ -n "${VRX_FOLLOW:-}" ]; then
        # Three seconds, status 3. Sooner, status 0, only if a dump file has
        # appeared with no request pending: after a radio reconnect kestrel
        # reopens its dump by name, a new file now that the name is removed.
        while status=0; "$VRX_FOLLOW" follow rotated 3000 <&3 || status=$?; [ "$status" -eq 0 ]; do
            cat <&3
            exec 3<vdump.bin
            rm vdump.bin
        done
        [ "$status" -eq 3 ] || exit 1
        continue
    fi
    read -r uptime rest < /proc/uptime
    until_s=$((${uptime%.*} + 3))
    while :; do
        cat <&3
        usleep 5000
        read -r uptime rest < /proc/uptime
        [ "${uptime%.*}" -lt "$until_s" ] || break
    done
done
