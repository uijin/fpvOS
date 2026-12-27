# Watch the Ascent VRX Pro over USB

- [2026-12-16 交接紀錄｜720p60 即時轉送、Mac 收包與下一步排程實驗](VRX-HANDOFF-2026-12-16.zh-TW.md)
- [UDP 整幀、逐片與定時轉送、限時取樣及離線重播（實驗版）](VRX-SLICE.zh-TW.md)
- [VRX 端 WebRTC 播放器安裝與 USB／Wi-Fi 收看（實驗版）](VRX-WEBRTC.zh-TW.md)
- [H.265 串流架構、實測與原生 RTP 轉送提案（繁體中文）](VRX-HEVC-ARCHITECTURE.zh-TW.md)
- [VRX Pro 重刷 fpvOS 後的操作清單（繁體中文）](VRX-POST-FLASH.zh-TW.md)

For bench viewing, the Mac can decode the camera's H.265 stream directly.
This skips the receiver's screen encoder and web player. The receiver's HUD
and menus are absent. The SSH connection can still stall, so keep the primary
display available. Tested with fpvOS 2026.11.beta1, kestrel-gnd 73df1622 and
a 1280×720 camera at 60 and 100 fps.

## Direct UDP from the VRX

The Mac needs Python 3, OpenSSH and Go. For the SDL2 window, also install
the Xcode Command Line Tools, pkg-config, SDL2 and FFmpeg development
libraries. With Homebrew, run `brew install go pkg-config sdl2 ffmpeg`.
For the 720p100 camera setting, use one of these commands at a time.

```sh
# Live SDL2 window on UDP 5601
python3 scripts/vrx-hevc.py --udp --live --fps 100

# QGroundControl on UDP 5600
python3 scripts/vrx-hevc.py --udp --qgc --fps 100

# Decode 360 frames on UDP 5601 without displaying them
python3 scripts/vrx-hevc.py --udp --check --fps 100
```

For these FFmpeg commands, match `--fps` to the actual source rate (100 for
Ascent 720p100, even though its stored mode code is 120). The default is 60.
For QGroundControl, select
**UDP h.265 Video Stream** on **0.0.0.0:5600**.

The commands above use the original FFmpeg path. The Go 1.20+ senders share
the capture script and run without FFmpeg on the VRX: `--native` sends each
complete picture immediately, `--slice` forwards slices early, and `--paced`
and `--spread` hold complete pictures briefly to smooth their bursts.

For QGroundControl the setup that flight testing settled on is one option.
Open QGroundControl first, close any WebRTC viewing tabs, then run

```sh
python3 scripts/vrx-hevc.py --recommended
```

It stands for `--udp --spread --buffer-ms 60 --qgc --fine-poll`. The VRX
sends HEVC directly to UDP 5600 over USB and holds each complete picture for
up to 60 ms, so that a keyframe arriving late does not show as a stutter. In
flight a keyframe comes about 40 ms late at the median; 60 ms left a fifth of
the long intervals that 35 ms did, and more than 60 bought almost nothing
(flights of 2026-12-19, in `docs/VRX-SLICE.zh-TW.md`).
A sender or `--buffer-ms` (0–100) named beside it replaces that part:
`--recommended --native` for the lowest latency, `--recommended --buffer-ms 35`
for about 20 ms less delay and more stutter at range.

Flown with fpvOS 2026.11.beta1 (kestrel-gnd 73df162) and, from 2026-12-27,
fpvOS 2026.12.beta1 (kestrel-gnd d2bae93). Nothing is installed on the VRX,
so a new firmware needs only SSH key access from the Mac.

These senders read the frame rate from the stream, so they need no `--fps`
and follow a change of camera mode. A session also survives a battery change:
when the Air Unit goes off the sender waits, says so, and carries on from the
next keyframe when video returns. With `--osd` it waits at the start as well,
for an Air Unit that is not on yet: the HUD and the menu work meanwhile.
Without it a start with no video ends after 20 to 40 seconds. The terminal reports actual wait and RTP
marker intervals every five seconds. Scheduling delays can exceed the limit.
With a 720p60 camera the delay from camera to screen measured about 119 ms
this way and 86 ms with `--native`. The messages, the statistics and the
measurements behind these choices are in the
[notes on the experiments](VRX-SLICE.zh-TW.md).

The stream is the camera's own, so it has no HUD. As an experiment, `--osd`
also sends what kestrel-gnd draws on the receiver's OSD plane, for a viewer
that lays it over the video: [UVC_Viewer](https://github.com/uijin/UVC_Viewer)
(its `fpvos-rtp` branch) with `--rtp`, which takes the place of QGroundControl
on UDP 5600. Nothing on
the receiver is changed. The notes describe how it reads the plane and what
it costs.

The receiver's menu is drawn on that plane too, and the viewer can work it:
with K turned on there, W A S D, E (OK), Q (back) and R (record) stand in for
the receiver's buttons. They come back along the HUD's connection to a
virtual keyboard that `--osd` makes on the receiver for the session. BIND is
left to the real button.

By default the Mac cross-compiles `scripts/vrx-strip.go` for ARM64 Linux
and transfers it over SSH to a private temporary directory on the VRX.
It strips AR8030 metadata before FFmpeg parses the stream. This avoids
mistaking bytes inside a camera header for an HEVC start code.
The VRX runs its own FFmpeg to packetize the captured HEVC as RTP payload
type 96. It sends directly over USB to the Mac address from the SSH session
(normally 192.168.3.200). The video is unencrypted and skips the Mac's
FFmpeg muxer and pacing buffer. After startup SSH stays open for control
only. Keep the terminal open. Press **Q** in SDL2 or **Ctrl+C** in the
terminal to stop. The sender removes its helper on normal exit. No startup
scripts or firmware changes are installed.

This uses the same rotating capture files described below, so it still needs
the VRX's diagnostic capture feature and free tmpfs space. The default FFmpeg
path requires the HEVC demuxer, setts and RTP/UDP output on the VRX.
If prompted, allow local network access for the receiver. In live mode,
the terminal reports the sender address, incoming frame rate and RTP
sequence gaps. Gaps indicate missing or reordered datagrams. The separate
SDL2 rates measure decoding and presentation on the Mac.

## Playback over SSH

Connect the VRX over USB, power the camera and wait for the link. For minimum
buffering on macOS, use Python 3, OpenSSH, a C compiler and pkg-config with
SDL2 and FFmpeg development libraries. With Xcode Command Line Tools installed,
Homebrew can provide the other dependencies (`brew install pkg-config sdl2 ffmpeg`).
Run this from the fpvOS checkout.

```sh
python3 scripts/vrx-hevc.py --live
```

Enter the VRX password at the SSH prompt. Press **Q** in the video window to
stop. The default SSH destination is `root@192.168.3.1`. Use `--host` for
another SSH destination.

The live viewer builds in a temporary directory and displays the most recent
decoded frame without a playback clock. During bursts it skips presenting older
frames while still decoding them for reference. It supports 8-bit 4:2:0 HEVC.
Every five seconds it reports decoding and presentation rates and the time
spent parsing, decoding and submitting frames on the Mac. This excludes camera
and network delay, waiting for input and physical display refresh.

For compatibility, omit `--live` to use FFplay without a C compiler or SDL2
development files. FFplay can add noticeable latency. For FFplay and the
decoder check, set `--fps` to match the camera (default 60) because the raw
stream lacks container timestamps.

To compare smoothness with more buffering, run
`python3 scripts/vrx-hevc.py --buffered`. FFmpeg copies the original HEVC
into a local MPEG-TS pipe with timestamps based on `--fps` (default 60).
It uses `-flush_packets 0` so it can batch writes. FFplay follows the video
clock with frame dropping disabled. This can add delay if playback falls
behind. The USB SSH connection remains the same. Press **Q** to close.

If the HDMI connector is disconnected the script forces it on for this boot,
so kestrel-gnd can start without a monitor. It leaves that setting on for the
web viewer. A reboot restores automatic connector detection. No YAML or
firmware changes are needed.

## QGroundControl with the SSH video transport

Select **UDP h.265 Video Stream** with the UDP address **0.0.0.0:5600** in
QGroundControl. Stop any other VRX viewer first. With FFmpeg installed, run

```sh
python3 scripts/vrx-hevc.py --qgc
```

Enter the SSH password and leave the command running. Press **Ctrl+C** to stop.
The Mac forwards the original HEVC stream as RTP payload type 96 to
`127.0.0.1:5600` without decoding or encoding. The VRX-to-Mac link still uses
SSH over USB. Set `--fps` to match the camera (default 60) for correct RTP
timestamps. No SDP file is required. This mode does not forward telemetry.

On the VRX, the shell helper sends the captured bytes to SSH's standard
output. They cross the USB network in the SSH connection (TCP port 22).
On the Mac, Python removes the radio headers and FFmpeg packetizes HEVC as
RTP. Both the pacing socket and the final UDP destination are on loopback.

By default the forwarder buffers about 25 ms to smooth irregular frame
arrivals. Change the target with `--buffer-ms` (0–200). To bypass the pacing
socket and send straight from FFmpeg to QGroundControl, use
`python3 scripts/vrx-hevc.py --qgc --buffer-ms 0`. This still uses SSH.

With pacing enabled, the camera diagnostics report frame counter gaps and
capture intervals from the radio headers. The RTP diagnostics compare the
intervals between complete pictures at the pacer's input and output. The
95th percentile shows how long the slower intervals are. Mean wait is the
extra time spent in the pacer. These measurements do not cover decoding or
display inside QGroundControl.

## Check decoding

```sh
python3 scripts/vrx-hevc.py --check
```

This uses FFmpeg to decode 360 frames without a window or a saved video.
At 60 fps it should take about six seconds after the first keyframe. This
checks throughput. To measure end-to-end delay, film a running millisecond
clock and its Mac preview together and compare the two readings.

## How capture works

The receiver helper uses kestrel-gnd's `/tmp/vdump.req` diagnostic feature.
It reads growing tmpfs files every few milliseconds, requests a new file
every two to three seconds and drains the old one before switching. Each
request expires after six seconds of receiver clock time, checked as video
arrives, with a firmware cap of about 64 MiB per file. The reader requires
at least 70,000 KiB free in /tmp before each request. A slow Mac cannot
block the receiver on a pipe. The Mac removes AR8030 metadata, keeps the
HEVC parameter sets and waits for a random-access picture before playback.

- Use one viewer at a time. Avoid running another video dump concurrently.
  The script refuses to overwrite existing capture files. A capture that was
  killed outright leaves its lock behind: the next one clears it once the
  process named in it is gone, and refuses while it is still running.
- If there is no video, check that the Air Unit is linked and sending normal
  whole pictures with periodic keyframes. Independent strip streams are
  unsupported. Check the receiver log in `/tmp/kestrel-gnd.log`.
- A short probe can produce a frame-rate estimation warning. The supplied
  camera rate is used. With the FFmpeg and SSH paths, close the player and
  reconnect if the camera changes mode or the link drops. The Go senders
  follow a change of mode and wait for video to return.
