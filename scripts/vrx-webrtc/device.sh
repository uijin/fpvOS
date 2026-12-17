#!/bin/sh
# Sent to the USB SSH session by deploy.py. Never changes the vendor services.
set -eu
dir=/opt/fpvos-webrtc
init=/etc/init.d/S85fpvos-webrtc
log=/tmp/fpvos-webrtc.log
fail() { echo "$*" >&2; exit 1; }
case "$1" in
    check|install|update)
        [ "$(uname -m)" = aarch64 ] || fail 'Expected ARM64 Linux'
        [ -x /bin/bash ] || fail 'Missing bash'
        strings /usr/bin/kestrel-gnd | grep -qF /tmp/vdump.req || fail 'Missing diagnostic capture support'
        [ -r /proc/net/udp ] && [ -d /proc/self/fd ] || fail 'Cannot inspect local UDP sockets'
        ffmpeg -hide_banner -muxers 2>&1 | grep -q ' E  *tee ' || fail 'Missing FFmpeg tee muxer'
        ffmpeg -hide_banner -h muxer=rtp 2>&1 | grep -q skip_rtcp || fail 'Missing FFmpeg RTP muxer'
        ffmpeg -hide_banner -bsfs 2>&1 | grep -qx setts || fail 'Missing FFmpeg setts'
        ffmpeg -hide_banner -h demuxer=hevc 2>&1 | grep -q framerate || fail 'Missing HEVC framerate'
        [ "$(df -k /tmp | awk 'END {print $4}')" -ge 70000 ] || fail 'Not enough tmpfs space'
        df -k / /tmp
        [ "$1" = install ] || [ "$1" = update ] || exit 0
        if [ "$1" = install ]; then
            [ ! -e "$dir" ] && [ ! -L "$dir" ] && [ ! -e "$init" ] && [ ! -L "$init" ] ||
                fail 'Existing installation or path conflict. Inspect it before reinstalling.'
        else
            [ -f "$dir/SHA256SUMS" ] && [ -x "$init" ] && [ ! -L "$dir" ] || fail 'Viewer is not installed'
            cmp "$init" "$dir/S85fpvos-webrtc" || fail 'Init file changed, leaving it in place'
            # The fps file may have been changed on the device.
            (cd "$dir" && grep '  mediamtx$' SHA256SUMS | sha256sum -c -) || fail 'MediaMTX checksum failed'
        fi
        umask 077
        mkdir -p /opt
        [ "$(df -k /opt | awk 'END {print $4}')" -ge "$2" ] || fail 'Not enough space in /opt'
        stage=$(mktemp -d /opt/.fpvos-webrtc.XXXXXX)
        trap 'rm -rf "$stage"' EXIT
        tar -xf - -C "$stage"
        cd "$stage"
        sha256sum -c SHA256SUMS
        if [ "$1" = update ]; then
            cmp "$init" S85fpvos-webrtc || fail 'Init version mismatch'
            # Share the large binary across the swap on the small root partition.
            ln "$dir/mediamtx" mediamtx
            cp "$dir/LICENSE" LICENSE
            sha256sum mediamtx LICENSE >> SHA256SUMS
            if [ ! -f fps ]; then
                cp "$dir/fps" fps
                sha256sum fps >> SHA256SUMS
            fi
            case "$(cat fps)" in 60|100) ;; *) fail 'Invalid camera fps' ;; esac
        fi
        ./mediamtx --version
        cd /
        if [ "$1" = update ]; then
            backup=$(mktemp -d /opt/.fpvos-previous.XXXXXX)
            "$init" stop
            # Invoked by the EXIT trap if the swap or startup fails.
            # shellcheck disable=SC2329
            restore_previous() {
                if [ -d "$backup/old" ]; then
                    if [ -d "$dir" ]; then
                        "$init" stop || return 1
                        mv "$dir" "$stage"
                    fi
                    mv "$backup/old" "$dir"
                fi
                "$init" start
                rm -rf "$stage"
                rmdir "$backup"
            }
            trap restore_previous EXIT
            mv "$dir" "$backup/old"
            mv "$stage" "$dir"
            "$init" start
            sleep 2
            if ! "$init" status || ! "$dir/viewer" health; then
                tail -n 20 "$log" >&2 || true
                fail 'Update failed. Rolling back.'
            fi
            trap - EXIT
            rm -rf "$backup"
            echo "WebRTC fps: $(cat "$dir/fps")"
            exit 0
        fi
        mv "$stage" "$dir"
        trap - EXIT
        # Only remove the files we installed if the first start fails.
        rollback() {
            if [ -x "$init" ]; then "$init" stop || return 1; fi
            rm -f "$init"
            rm -rf "$dir"
        }
        trap rollback EXIT
        cp "$dir/S85fpvos-webrtc" "$init"
        chmod 755 "$init"
        "$init" start
        sleep 2
        if ! "$init" status || ! "$dir/viewer" health; then
            tail -n 20 "$log" >&2 || true
            fail 'First start failed. Rolling back.'
        fi
        trap - EXIT
        ;;
    status|start|stop|restart|remove)
        [ -f "$dir/SHA256SUMS" ] && [ -x "$init" ] || fail 'Viewer is not installed'
        case "$1" in
            remove)
                cmp "$init" "$dir/S85fpvos-webrtc" || fail 'Init file changed, leaving it in place'
                "$init" stop
                rm -f "$init"
                rm -rf "$dir"
                ;;
            status)
                tail -n 20 "$log" 2>/dev/null || true
                "$init" status
                "$dir/viewer" health
                ;;
            *) "$init" "$1" ;;
        esac
        ;;
    *) fail 'Unknown command' ;;
esac
