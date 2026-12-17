# The Mac provides capture() and passes the frame rate and destination port.
# Keep the control channel open for a clean stop, with no video on stdout.
set -eu
peer=${SSH_CONNECTION%% *}
case "$peer" in
    192.168.3.*) ;;
    *) echo "Connect via the VRX USB network" >&2; exit 1 ;;
esac
command -v ffmpeg >/dev/null || { echo "VRX FFmpeg missing" >&2; exit 1; }
test "$(uname -m)" = aarch64 || { echo "Expected an ARM64 VRX" >&2; exit 1; }
work=$(mktemp -d /tmp/vrx-udp.XXXXXX)
trap 'rm -f "$work/strip"; rmdir "$work"' EXIT
trap 'exit 1' HUP INT TERM
head -c "$3" > "$work/strip"
test "$(wc -c < "$work/strip")" -eq "$3"
chmod 700 "$work/strip"
fps=$1
url="rtp://$peer:$2?pkt_size=1200"
destination="$peer:$2"
# Top-level RTP makes ffmpeg build an SDP even with stdout redirected.
# Cached and in-band HEVC parameter sets can overflow its SDP conversion.
# Use one RTP child of tee. On builds without tee, a stream-copy null output
# also disables automatic SDP. Both paths keep VPS/SPS/PPS in the stream.
if ffmpeg -hide_banner -muxers 2>/dev/null | grep -q ' E  *tee '; then
    set -- -map 0:v:0 -c:v copy -bsf:v "setts=ts=N/($fps*TB):duration=1/($fps*TB)" \
        -f tee "[f=rtp:payload_type=96:rtpflags=skip_rtcp:flush_packets=1]$url"
else
    set -- -map 0:v:0 -c:v copy -f null - \
        -map 0:v:0 -c:v copy -bsf:v "setts=ts=N/($fps*TB):duration=1/($fps*TB)" \
        -f rtp -payload_type 96 -rtpflags skip_rtcp -flush_packets 1 "$url"
fi
{
    capture | "$work/strip" --ready | (
        IFS= read -r marker || exit 1
        [ "$marker" = HEVC ] || exit 1
        echo "VRX sending RTP/H.265 to $destination" >&2
        exec ffmpeg -nostdin -hide_banner -loglevel error \
            -f hevc -framerate "$fps" -probesize 32768 -analyzeduration 1 -i pipe:0 \
            "$@" >/dev/null
    ) &
    sender=$!
    trap 'kill "$sender" 2>/dev/null || true; wait "$sender" 2>/dev/null || true
          rm -f "$work/strip"; rmdir "$work"' EXIT
    # stdin reaches EOF on player exit or SSH disconnect.
    while read -r _; do kill -0 "$sender" 2>/dev/null || exit 1; done
    exit 0
}
