#!/usr/bin/env python3
"""Watch an Ascent VRX Pro's original HEVC stream over USB UDP or SSH."""

import argparse
from collections import deque
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import os
from pathlib import Path
import select
import shlex
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time


def hevc_units(source, diagnostics=False):
    """Split Annex B, skipping the AR8030 headers between slices."""
    data = bytearray()
    start = b"\0\0\1"
    keyed = False
    last_picture = last_stamp = None
    intervals = []
    gaps = 0
    while True:
        chunk = source.read1(65536)
        data.extend(chunk)
        while True:
            i = data.find(start)
            if i < 0:
                del data[:-2]
                break
            del data[:i]
            if len(data) < 5:
                break
            # The fixed header can contain a false start code (e.g. the
            # picture counter). Skip it and its extensions as a single unit.
            if data[3] == 0x80:
                if len(data) < 45:
                    break
                extra = data[34]
                if extra <= 64 and sum(data[5:45]) % 256 == data[4]:
                    if len(data) < 45 + extra:
                        break
                    if diagnostics:
                        # The counter and capture time repeat on every slice.
                        picture = int.from_bytes(data[15:17], "little")
                        stamp = int.from_bytes(data[21:25], "little")
                        if last_picture is not None and picture != last_picture:
                            gaps += (picture - last_picture) % 65536 != 1
                            intervals.append(((stamp - last_stamp) % 2**32) / 1000)
                            if len(intervals) == 300:
                                print(f"Camera {data[12]} fps: {gaps} counter gaps in 300 frames, "
                                      f"capture interval p95 {sorted(intervals)[285]:.1f} ms, "
                                      f"max {max(intervals):.1f} ms", file=sys.stderr)
                                gaps = 0
                                intervals.clear()
                        last_picture, last_stamp = picture, stamp
                    del data[:45 + extra]
                    continue
            end = data.find(start, 3)
            if end < 0:
                if chunk:
                    if len(data) > 4 * 1024 * 1024:
                        raise ValueError("No NAL boundary in 4 MiB of video")
                    break
                end = len(data)
            nal = bytes(data[3:end]).rstrip(b"\0")
            del data[:end]
            if len(nal) < 2 or nal[0] & 0x80 or not nal[1] & 7:
                continue
            # Joining on a predicted picture would show corruption until
            # the first random-access picture. Keep the parameter sets.
            kind = nal[0] >> 1
            if 16 <= kind <= 21 and len(nal) > 2 and nal[2] & 0x80:
                keyed = True
            if keyed or kind in (32, 33, 34):
                yield b"\0\0\0\1" + nal
        if not chunk:
            return


def qgc_command(fps, port=5600):
    """Packetize the camera stream for QGroundControl's UDP H.265 source."""
    if fps <= 0:
        raise ValueError("Camera frame rate must be positive")
    # Generate timestamps in the demuxer's time base. The RTP muxer
    # converts these to its 90 kHz clock.
    return ["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin",
            "-f", "hevc", "-framerate", str(fps), "-probesize", "32",
            "-analyzeduration", "1", "-i", "pipe:0", "-map", "0:v:0", "-c:v", "copy",
            "-bsf:v", f"setts=ts=N/({fps}*TB):duration=1/({fps}*TB)",
            "-f", "rtp", "-payload_type", "96", "-rtpflags", "skip_rtcp",
            "-flush_packets", "1", f"rtp://127.0.0.1:{port}?pkt_size=1200"]


def frame_deadline(previous, arrived, period, delay):
    """Follow the camera cadence, gently correcting clock drift and bursts."""
    target = arrived + delay
    if previous is None or arrived - previous > 4 * period:
        return target
    due = previous + period
    # Avoid following each packet's jitter. Correct at most 2% per frame,
    # unless catching up after a pause or a long burst.
    shift = max(-period * .02, min(period * .02, (target - due) * .025))
    return max(arrived, min(due + shift, target + period))


def pace_rtp(sock, stop, fps, delay, destination):
    """Group the muxer's packets by picture and pace them on localhost."""
    ready = deque()
    packets = []
    stamp = previous = None
    last_in = last_out = None
    incoming, outgoing, waits = [], [], []
    period = 1 / fps
    while not stop.is_set():
        now = time.monotonic()
        if ready and ready[0][0] <= now:
            _, arrival, group = ready.popleft()
            for packet in group:
                sock.sendto(packet, destination)
            sent = time.monotonic()
            if last_out is not None:
                incoming.append(1000 * (arrival - last_in))
                outgoing.append(1000 * (sent - last_out))
                waits.append(1000 * (now - arrival))
            last_in, last_out = arrival, sent
            if len(waits) >= fps * 5:
                p95 = int(.95 * len(waits))
                print(f"RTP {1000 * len(outgoing) / sum(outgoing):.1f} fps, "
                      f"interval p95: {sorted(incoming)[p95]:.1f} ms in, "
                      f"{sorted(outgoing)[p95]:.1f} ms out; "
                      f"max out {max(outgoing):.1f} ms, mean wait {sum(waits)/len(waits):.1f} ms",
                      file=sys.stderr)
                incoming.clear()
                outgoing.clear()
                waits.clear()
            continue
        # macOS coalesces long waits by several ms. Limit the final wait
        # without spinning when the input is idle.
        timeout = .1
        if ready:
            remaining = ready[0][0] - now
            timeout = remaining / 2 if remaining > .002 else min(.001, remaining)
        if not select.select([sock], [], [], timeout)[0]:
            continue
        packet = sock.recv(2048)
        if len(packet) < 12 or packet[1] & 127 != 96:
            continue
        if packet[4:8] != stamp:
            packets = []
            stamp = packet[4:8]
        packets.append(packet)
        if packet[1] & 128:  # RTP marker ends a picture, including all its slices.
            arrived = time.monotonic()
            previous = frame_deadline(previous, arrived, period, delay)
            ready.append((previous, arrived, packets))
            packets = []


def forward_qgc(args):
    print("QGroundControl: RTP/H.265 to 127.0.0.1:5600 (Ctrl+C to stop)", file=sys.stderr)
    if args.buffer_ms == 0:
        return run_viewer(args.host, qgc_command(args.fps))
    if not 0 < args.buffer_ms <= 200:
        raise ValueError("--buffer-ms must be between 0 and 200")
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock, ThreadPoolExecutor(1) as pool:
        sock.bind(("127.0.0.1", 0))
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 512 * 1024)
        command = qgc_command(args.fps, sock.getsockname()[1])
        stop = threading.Event()
        worker = pool.submit(pace_rtp, sock, stop, args.fps, args.buffer_ms / 1000,
                             ("127.0.0.1", 5600))
        try:
            return run_viewer(args.host, command, worker)
        finally:
            stop.set()
            worker.result()


def buffered_commands(fps):
    """Keep the HEVC bitstream, carrying picture timestamps in a local TS pipe."""
    if fps <= 0:
        raise ValueError("Camera frame rate must be positive")
    mux = ["ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin",
           "-f", "hevc", "-framerate", str(fps), "-probesize", "32",
           "-analyzeduration", "1", "-i", "pipe:0", "-map", "0:v:0", "-c:v", "copy",
           "-bsf:v", f"setts=ts=N/({fps}*TB):duration=1/({fps}*TB)",
           "-flush_packets", "0", "-f", "mpegts", "pipe:1"]
    player = ["ffplay", "-hide_banner", "-nostats", "-autoexit", "-sync", "video",
              "-noframedrop", "-window_title", "fpvOS | Buffered HEVC",
              "-f", "mpegts", "-analyzeduration", "150000", "-i", "pipe:0"]
    return mux, player


def udp_script():
    capture = Path(__file__).with_suffix(".sh").read_bytes()
    sender = Path(__file__).with_name("vrx-udp.sh").read_bytes()
    return b"capture() (\n" + capture + b"\n)\n" + sender


def receive_hevc(packet, partial):
    """Convert FFmpeg's RTP HEVC payloads (no DONL) back to Annex B."""
    prefix = b"\0\0\0\1"
    if len(packet) < 14 or packet[0] != 128 or packet[1] & 127 != 96:
        partial.clear()
        return b""
    payload = packet[12:]
    kind = (payload[0] >> 1) & 63
    if kind == 49 and len(payload) > 3:  # fragmentation unit
        header = payload[2]
        if header & 128:
            partial.clear()
            partial.extend([(payload[0] & 129) | ((header & 63) << 1), payload[1]])
        if partial:
            partial.extend(payload[3:])
            if len(partial) > 4 * 1024 * 1024:
                partial.clear()
            elif header & 64:
                nal = prefix + partial
                partial.clear()
                return nal
        return b""
    partial.clear()
    if kind == 48:  # aggregation packet
        data = bytearray()
        pos = 2
        while pos < len(payload):
            size = int.from_bytes(payload[pos:pos+2], "big")
            pos += 2
            if size < 2 or pos + size > len(payload):
                return b""
            data.extend(prefix + payload[pos:pos+size])
            pos += size
        return bytes(data)
    return prefix + payload if kind < 48 else b""


RTP_DIR = Path(__file__).resolve().with_name("vrx-rtp")
# The senders that hold a picture for up to --buffer-ms after it arrives.
LIMITED = ("paced", "spread")
# --osd: the TCP port a viewer takes the receiver's HUD on (vrx-rtp/osd.go).
OSD_PORT = 5602
# --recommended: the sender and wait limit docs/VRX-SLICE.zh-TW.md settles on
# for QGroundControl: 60 ms from the flights of 2026-12-19, where it left a
# fifth of the long intervals 35 ms did and the pilot felt no lag.
RECOMMENDED_SENDER, RECOMMENDED_BUFFER_MS = "spread", 60
# An access unit delimiter. A raw HEVC parser hands a picture to the decoder
# only when it sees the next one start: this, after a picture's last packet,
# saves the viewer one frame period.
PICTURE_END = b"\0\0\0\1\x46\x01\x50"


def build_sender(binary, native, host=False):
    env = dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOWORK="off", GOPROXY="off")
    if not host:
        env.update(GOOS="linux", GOARCH="arm64")
    source = "." if native else str(RTP_DIR.parent / "vrx-strip.go")
    subprocess.run(["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(binary), source],
                   cwd=RTP_DIR if native else None, check=True, env=env)


def sender_fps(args):
    """The native senders' -fps: 0 has them follow the rate the camera's headers say."""
    native = args.sender in ("frame", "slice", *LIMITED)
    return 0 if native and getattr(args, "auto_fps", False) else args.fps


def sender_command(args, port, size):
    if not args.sender and not args.probe:
        return shlex.join(["sh", "-c", udp_script().decode(), "vrx-udp",
                           str(args.fps), str(port), str(size)])
    cmd = ["sh", "-c", (RTP_DIR / "launch.sh").read_text(), "vrx-rtp",
           str(size), str(0 if args.probe else port), "-mode", args.sender or "probe",
           "-fps", str(sender_fps(args)), "-capture", Path(__file__).with_suffix(".sh").read_text()]
    if args.sender in LIMITED:
        cmd.extend(["-buffer-ms", str(args.buffer_ms)])
    if args.fine_poll:
        cmd.append("-fine-poll")
    if getattr(args, "osd", False):
        cmd.extend(["-osd-port", str(OSD_PORT)])
    if args.timing_log:
        cmd.append("-timing-log")
    if args.probe:
        cmd.extend(["-seconds", str(args.seconds or 10)])
        if args.record:
            cmd.append("-record")
    return shlex.join(cmd)


def replay_pictures(source, decoder):
    """Only submit complete RTP access units during offline validation."""
    partial = bytearray()
    picture = bytearray()
    stamp = None
    frames = incomplete = 0
    while size := source.read(2):
        n = int.from_bytes(size, "big")
        packet = source.read(n)
        if (len(size) != 2 or not 14 <= n <= 1200 or len(packet) != n
                or packet[0] != 128 or packet[1] & 127 != 96):
            raise ValueError("Invalid replay datagram")
        if stamp is not None and packet[4:8] != stamp:
            # A sender may already have forwarded some slices before a loss.
            incomplete += 1
            partial.clear()
            picture.clear()
        stamp = packet[4:8]
        picture.extend(receive_hevc(packet, partial))
        if len(picture) > 8 * 1024 * 1024:
            raise ValueError("Oversized replay picture")
        if packet[1] & 128:
            if partial or not picture:
                raise ValueError("Incomplete RTP payload at end of picture")
            decoder.write(picture)
            picture.clear()
            stamp = None
            frames += 1
    if stamp is not None:
        print("Ignored unmarked slice data at end of recording", file=sys.stderr)
    return frames, incomplete


def check_replay(cmd):
    # FFmpeg can report missing references yet exit 0 even with -xerror.
    # Count output frames independently, without fps duplication or dropping.
    decoder = ["ffmpeg", "-hide_banner", "-nostdin", "-v", "error", "-xerror",
               "-abort_on", "empty_output", "-f", "hevc", "-i", "pipe:0",
               "-nostats", "-progress", "pipe:1", "-fps_mode", "passthrough", "-f", "null", "-"]
    with tempfile.TemporaryFile() as progress, tempfile.TemporaryFile() as errors:
        with subprocess.Popen(decoder, stdin=subprocess.PIPE, stdout=progress, stderr=errors) as ff:
            with subprocess.Popen(cmd, stdout=subprocess.PIPE) as sender:
                try:
                    frames, incomplete = replay_pictures(sender.stdout, ff.stdin)
                except BrokenPipeError:
                    frames, incomplete = 0, 0
        progress.seek(0)
        decoded = 0
        for line in progress:
            if line.startswith(b"frame="):
                decoded = int(line.partition(b"=")[2])
        errors.seek(0)
        message = errors.read(2048).decode(errors="replace").strip()
    summary = f"{decoded} decoded, {frames} RTP markers, {incomplete} incomplete before next timestamp"
    if sender.returncode or ff.returncode or message or not frames or decoded != frames or incomplete:
        if message:
            print(message, file=sys.stderr)
        raise ValueError(f"RTP decode check failed ({summary})")
    print(f"RTP decode check passed ({summary})", file=sys.stderr)
    return 0


def replay_capture(args):
    """Replay recorded, fixed-rate or bounded whole-picture timing."""
    with tempfile.TemporaryDirectory(prefix="vrx-replay-") as tmp:
        binary = Path(tmp) / "rtp"
        build_sender(binary, True, host=True)
        if args.timing:
            # Compare send schedules on the recorded arrival times. No video is sent.
            return subprocess.run([str(binary), "-replay", str(args.replay), "-fps", str(args.fps),
                                   "-mode", "timing", "-buffer-ms", str(args.buffer_ms)]).returncode
        cmd = [str(binary), "-replay", str(args.replay), "-fps", str(sender_fps(args)),
               "-mode", args.sender or "probe"]
        if args.sender in LIMITED:
            cmd.extend(["-buffer-ms", str(args.buffer_ms)])
        if args.qgc:
            cmd.extend(["-dest", "127.0.0.1:5600"])
        if not args.check:
            return subprocess.run(cmd).returncode
        return check_replay(cmd)


def recording_summary(output):
    """Validate the saved FPVRAW1 boundaries without loading the video into RAM."""
    size = output.seek(0, os.SEEK_END)
    output.seek(0)
    if output.read(8) != b"FPVRAW1\n":
        raise ValueError("Invalid probe output")
    last = 0
    while True:
        header = output.read(12)
        if len(header) != 12:
            raise ValueError("Incomplete probe output")
        at, length = struct.unpack(">QI", header)
        if not last <= at <= 300_000_000 or length > 65536:
            raise ValueError("Invalid probe record")
        if length == 0:
            if output.tell() != size or size == 20:
                raise ValueError("Invalid probe ending")
            return last / 1_000_000, size
        output.seek(length, os.SEEK_CUR)
        last = at


def save_timing_log(output, path):
    """Publish what the VRX sent of its timing log, even if the session was cut short."""
    output.flush()
    output.seek(0)
    if output.readline() != b"FPVTIMING1\n":
        return 0
    pictures = sum(line.endswith(b"\n") for line in output)
    if pictures:
        os.link(output.name, path)
    return pictures


def direct_udp(args, viewer=None):
    if not 1 <= args.fps <= 240:
        raise ValueError("Expected 1 to 240 fps")
    if args.sender in LIMITED:
        rate = f"{sender_fps(args)} fps" if sender_fps(args) else "the camera's rate"
        print(f"Building VRX sender on Mac (ARM64, {rate}, {args.buffer_ms} ms limit)...",
              file=sys.stderr, flush=True)
    with tempfile.TemporaryDirectory(prefix="vrx-udp-") as tmp:
        binary = Path(tmp) / "strip"
        build_sender(binary, args.sender or args.probe)
        helper = binary.read_bytes()
    # Bind only the USB address. QGC owns its own socket on 5600.
    port = 5601 if viewer else 5600
    with ExitStack() as stack:
        if viewer:
            vrx = socket.gethostbyname(args.host.split("@")[-1])
            sock = stack.enter_context(socket.socket(socket.AF_INET, socket.SOCK_DGRAM))
            with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as route:
                route.connect((vrx, port))
                local = route.getsockname()[0]
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 512 * 1024)
            sock.bind((local, port))
            sock.settimeout(.25)
        remote = sender_command(args, port, len(helper))
        ssh = ["ssh", "-T", "-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=10",
               "-o", "ServerAliveCountMax=3", "--", args.host, remote]
        output = subprocess.DEVNULL
        saved = args.record or args.timing_log
        if saved:
            if saved.exists() or saved.is_symlink():
                raise ValueError(f"Recording already exists: {saved}")
            # Publish only after the transfer succeeds. A failed SSH session
            # must not leave an empty file that blocks retrying the command.
            output = stack.enter_context(tempfile.NamedTemporaryFile(dir=saved.parent))
        if args.sender in LIMITED:
            print(f"Connecting to {args.host} via SSH to upload the sender (UDP {port})...",
                  file=sys.stderr, flush=True)
        with subprocess.Popen(ssh, stdin=subprocess.PIPE, stdout=output) as control:
            player = None
            try:
                control.stdin.write(helper)
                control.stdin.flush()
                if viewer:
                    player = subprocess.Popen(viewer, stdin=subprocess.PIPE)
                partial = bytearray()
                previous = None
                frames = gaps = 0
                start = heartbeat = last = time.monotonic()
                while control.poll() is None:
                    now = time.monotonic()
                    if now - heartbeat > 1:
                        control.stdin.write(b"\n")
                        control.stdin.flush()
                        heartbeat = now
                    if not player:
                        time.sleep(.25)
                        continue
                    if player.poll() is not None:
                        return player.returncode
                    try:
                        packet, peer = sock.recvfrom(2048)
                    except socket.timeout:
                        if time.monotonic() - last > 25:
                            sys.exit("No UDP video received. Check the air link and USB network.")
                        continue
                    if peer[0] != vrx or len(packet) < 14 or packet[0] != 128 or packet[1] & 127 != 96:
                        continue
                    last = time.monotonic()
                    seq = int.from_bytes(packet[2:4], "big")
                    if previous is None:
                        print(f"Receiving RTP from {vrx}:{peer[1]} on {local}:{port}", file=sys.stderr)
                        start = last
                    elif (seq - previous) % 65536 != 1:
                        partial.clear()
                        gaps += 1
                    previous = seq
                    data = receive_hevc(packet, partial)
                    if packet[1] & 128:
                        data += PICTURE_END
                        frames += 1
                    if data:
                        player.stdin.write(data)
                        player.stdin.flush()
                    if last - start >= 5:
                        print(f"UDP {frames/(last-start):.1f} fps, {gaps} sequence gaps", file=sys.stderr)
                        frames = gaps = 0
                        start = last
                if args.probe:
                    if not control.returncode and args.record:
                        duration, size = recording_summary(output)
                        os.link(output.name, args.record)
                        print(f"Saved timestamped VRX sample to {args.record} "
                              f"({duration:.2f} s, {size / 1_000_000:.1f} MB)", file=sys.stderr)
                        if duration + 1 < (args.seconds or 10):
                            print("Warning: video ended before the requested duration", file=sys.stderr)
                    return control.returncode
                sys.exit("VRX UDP sender stopped")
            except BrokenPipeError:
                if player and player.poll() is not None:
                    return player.returncode
                sys.exit("VRX UDP session ended")
            finally:
                try:
                    control.stdin.close()
                except BrokenPipeError:
                    pass
                if player:
                    try:
                        player.stdin.close()
                    except BrokenPipeError:
                        pass
                    try:
                        player.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        player.kill()
                        player.wait()
                try:
                    control.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    control.terminate()
                if args.timing_log:
                    # The VRX writes the log every second: a stopped session keeps the rest.
                    control.wait()
                    pictures = save_timing_log(output, args.timing_log)
                    print(f"Saved the timing of {pictures} pictures to {args.timing_log}" if pictures
                          else "No timing log: no picture was sent", file=sys.stderr)


def stream_vrx(args):
    if args.replay:
        return replay_capture(args)
    if args.probe:
        return direct_udp(args)
    if args.udp and args.qgc:
        return direct_udp(args)
    if args.udp and not (args.live or args.check):
        sys.exit("Use --udp with --live, --check or --qgc")
    if args.buffered:
        mux, player = buffered_commands(args.fps)
        with subprocess.Popen(player, stdin=subprocess.PIPE) as window:
            try:
                status = run_viewer(args.host, mux, output=window.stdin)
                return window.returncode if window.poll() is not None else status
            finally:
                window.stdin.close()
                if window.poll() is None:
                    window.terminate()

    if args.live:
        with tempfile.TemporaryDirectory(prefix="vrx-live-") as tmp:
            viewer = str(Path(tmp) / "vrx-live")
            flags = subprocess.check_output(
                ["pkg-config", "--cflags", "--libs", "sdl2", "libavcodec", "libavutil"],
                text=True)
            subprocess.run(["cc", "-O2", str(Path(__file__).with_name("vrx-live.c")),
                            "-o", viewer, *shlex.split(flags)], check=True)
            if args.udp:
                return direct_udp(args, [viewer])
            return run_viewer(args.host, [viewer])

    player = "ffmpeg" if args.check or args.qgc else "ffplay"
    if not shutil.which(player):
        sys.exit(f"{player} is required. On macOS: brew install ffmpeg")
    if args.qgc:
        return forward_qgc(args)
    video = [player, "-hide_banner", "-f", "hevc", "-framerate", str(args.fps),
             "-probesize", "32", "-analyzeduration", "1", "-flags", "low_delay",
             "-threads", "1"]
    if args.check:
        video += ["-xerror", "-i", "pipe:0", "-frames:v", "360", "-f", "null", "-"]
    else:
        video += ["-loglevel", "warning", "-framedrop", "-sync", "ext", "-autoexit",
                  "-window_title", "fpvOS | USB HEVC", "-i", "pipe:0"]

    if args.udp:
        return direct_udp(args, video)
    return run_viewer(args.host, video)


def run_viewer(host, video, worker=None, output=None):
    script = Path(__file__).with_suffix(".sh").read_bytes()
    # Use a fresh SSH connection so closing it also stops the remote reader.
    ssh = ["ssh", "-T", "-o", "ControlPath=none", "-o", "ConnectTimeout=5",
           "-o", "ServerAliveInterval=3", "-o", "ServerAliveCountMax=2",
           "--", host, "sh -s"]
    with subprocess.Popen(ssh, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as rx:
        try:
            rx.stdin.write(script)
            rx.stdin.close()
            with subprocess.Popen(video, stdin=subprocess.PIPE, stdout=output, bufsize=0) as process:
                try:
                    for unit in hevc_units(rx.stdout, diagnostics=worker is not None):
                        if worker is not None and worker.done():
                            worker.result()
                        pending = memoryview(unit)
                        while pending:
                            pending = pending[os.write(process.stdin.fileno(), pending):]
                    sys.exit("VRX video stream ended")
                except BrokenPipeError:
                    return process.wait()
                finally:
                    if process.poll() is None:
                        process.terminate()
        finally:
            if rx.poll() is None:
                rx.terminate()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", default="root@192.168.3.1", help="SSH destination")
    parser.add_argument("--udp", action="store_true", help="send RTP directly from VRX to --live/--check (5601) or --qgc (5600)")
    parser.add_argument("--fps", type=int,
                        help="camera frame rate. Default: --native, --slice, --paced and --spread follow "
                             "the rate the camera's own headers say; everything else assumes 60")
    sender = parser.add_mutually_exclusive_group()
    sender.add_argument("--native", dest="sender", action="store_const", const="frame",
                        help="native RTP sender, wait for complete pictures")
    sender.add_argument("--slice", dest="sender", action="store_const", const="slice",
                        help="native RTP sender, forward arriving slices")
    sender.add_argument("--fixed", dest="sender", action="store_const", const="fixed",
                        help="replay complete pictures at --fps instead of recorded intervals "
                             "(paced in both --qgc and --check)")
    sender.add_argument("--paced", dest="sender", action="store_const", const="paced",
                        help="pace whole pictures on the VRX (--udp) or Mac (--replay) "
                             "with a maximum planned wait of --buffer-ms")
    sender.add_argument("--spread", dest="sender", action="store_const", const="spread",
                        help="as --paced, but pictures that arrive while one waits share the time left, "
                             "so none are sent together")
    parser.add_argument("--record", type=Path, help="save a timestamped --probe sample on the Mac "
                        "(over 10 seconds streams via USB/SSH during capture)")
    parser.add_argument("--seconds", type=int, help="probe for 1-120 seconds (default 10)")
    parser.add_argument("--replay", type=Path, help="use a local recording instead of SSH")
    parser.add_argument("--timing-log", type=Path,
                        help="with --udp and the native sender: save each sent picture's arrival and send "
                             "time (no video) for --replay ... --timing")
    parser.add_argument("--fine-poll", action="store_true",
                        help="experimental: the native sender or --probe reads the VRX capture file "
                             "every 1 ms, instead of about every 10 ms with cat and usleep")
    parser.add_argument("--buffer-ms", type=int,
                        help="maximum wait for --paced and --spread (0-100 ms, default 30), "
                             "or SSH QGC pacing delay (0-200 ms, default 25)")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--probe", action="store_true", help="measure slice timing without forwarding video")
    mode.add_argument("--check", action="store_true", help="decode 360 live frames or the full replay without a window")
    mode.add_argument("--live", action="store_true", help="render immediately using SDL2 and libavcodec")
    mode.add_argument("--buffered", action="store_true", help="play timed HEVC with FFmpeg packet flushing disabled")
    mode.add_argument("--qgc", action="store_true", help="send RTP/H.265 to QGroundControl on UDP 5600")
    mode.add_argument("--timing", action="store_true",
                      help="compare send schedules on a --replay recording at --buffer-ms "
                           "(0-100 ms, default 30), without playing it")
    parser.add_argument("--osd", action="store_true",
                        help="experimental: with --udp and a native sender, also send the receiver's HUD "
                             f"(its display's OSD plane) to TCP {OSD_PORT} on this Mac, for a viewer that "
                             "lays it over the video")
    parser.add_argument("--recommended", action="store_true",
                        help="a live session for QGroundControl with the recommended settings: "
                             f"--udp --{RECOMMENDED_SENDER} --buffer-ms {RECOMMENDED_BUFFER_MS} "
                             "--qgc --fine-poll. Another sender or --buffer-ms beside it "
                             "replaces that part")
    args = parser.parse_args()
    if args.recommended:
        if args.replay or args.probe or args.check or args.live or args.buffered or args.timing:
            parser.error("--recommended is the live QGroundControl session: beside it, only a sender, "
                         "--buffer-ms, --fps, --host and --timing-log")
        args.udp = args.qgc = args.fine_poll = True
        args.sender = args.sender or RECOMMENDED_SENDER
        if args.buffer_ms is None and args.sender in LIMITED:
            args.buffer_ms = RECOMMENDED_BUFFER_MS
    # Left out, the native senders read the rate from the stream. The Mac's
    # own players and the other modes still need a number.
    args.auto_fps = args.fps is None
    if args.auto_fps:
        args.fps = 60
    if args.timing and (not args.replay or args.sender or args.udp):
        parser.error("--timing requires --replay alone")
    if args.timing_log and (args.replay or args.probe or not (args.udp and args.sender)):
        parser.error("--timing-log requires --udp with --native, --slice or --paced")
    if args.osd and (args.replay or args.probe or not (args.udp and args.sender)):
        parser.error("--osd requires --udp with --native, --slice, --paced or --spread")
    if args.fine_poll and (args.replay or not (args.probe or (args.udp and args.sender))):
        parser.error("--fine-poll requires --probe, or --udp with --native, --slice or --paced")
    if args.sender == "fixed" or args.sender in LIMITED:
        if args.sender == "fixed" and (not args.replay or args.udp):
            parser.error("--fixed requires --replay without --udp")
        if args.sender in LIMITED and bool(args.replay) == args.udp:
            parser.error(f"--{args.sender} requires exactly one of --udp or --replay")
        if not 1 <= args.fps <= 240:
            parser.error(f"--{args.sender} requires --fps between 1 and 240")
    if args.buffer_ms is None:
        args.buffer_ms = 30 if args.sender in LIMITED or args.timing else 25
    elif args.timing:
        if not 0 <= args.buffer_ms <= 100:
            parser.error("--timing requires --buffer-ms between 0 and 100")
    elif (args.replay or args.udp) and args.sender not in LIMITED:
        parser.error("--buffer-ms with --udp or --replay requires --paced or --spread")
    if args.sender in LIMITED and not 0 <= args.buffer_ms <= 100:
        parser.error(f"--{args.sender} requires --buffer-ms between 0 and 100")
    if args.replay and not (args.probe or args.qgc or args.check or args.timing):
        parser.error("--replay needs --probe, --qgc, --check or --timing")
    if args.replay and not args.probe and not args.timing and not args.sender:
        parser.error("--replay playback needs --native, --slice, --fixed, --paced or --spread")
    if args.sender and (not (args.udp or args.replay) or not (args.qgc or args.live or args.check)):
        parser.error("select --udp or --replay and a supported playback mode")
    if (args.record or args.seconds is not None) and (not args.probe or args.replay):
        parser.error("--record and --seconds require a VRX --probe")
    if args.seconds is not None and not 1 <= args.seconds <= 120:
        parser.error("--seconds must be between 1 and 120")
    try:
        sys.exit(stream_vrx(args))
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(str(exc))
