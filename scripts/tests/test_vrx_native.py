"""Exercise the VRX senders over recorded AR8030 reads without USB or UDP."""
import argparse
import io
import os
from pathlib import Path
import re
import runpy
import shlex
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import unittest

CLI = Path(__file__).resolve().parents[1] / "vrx-hevc.py"
vrx = runpy.run_path(str(CLI))


def encode(fps):
    return subprocess.check_output([
        "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i",
        f"testsrc2=size=1280x720:rate={fps}", "-frames:v", "12", "-c:v", "libx265",
        "-preset", "ultrafast", "-x265-params", "slices=2:bframes=0:log-level=error",
        "-f", "hevc", "pipe:1"], timeout=30)


def sample(source, fps):
    # Two slices, one read per slice. Cross both wrapping metadata counters.
    prefix = b"\0\0\0\1"
    data = bytearray(b"FPVRAW1\n")
    pending = bytearray()
    index = 0
    for nal in re.split(rb"\x00\x00\x00?\x01", source):
        if not nal:
            continue
        if nal[0] >> 1 > 31:
            pending.extend(prefix + nal)
            continue
        assert bool(nal[2] & 128) == (index % 2 == 0)
        pic = index // 2
        header = bytearray(42)
        header[0], header[9], header[32] = 128, fps, (0x20, 0x41)[index % 2]
        struct.pack_into("<I", header, 4, len(prefix) + len(nal))
        struct.pack_into("<HHHI", header, 12, (65530 + pic) & 65535, 1280, 720,
                         (4294950000 + pic * 1000000 // fps) & 0xffffffff)
        header[1] = sum(header[2:]) & 255
        pending.extend(prefix + header + prefix + nal + b"\xee\x29\x55\x9f")
        while pending:
            chunk = pending[:65536]
            del pending[:65536]
            data.extend(struct.pack(">QI", index * 500000 // fps, len(chunk)) + chunk)
        index += 1
    assert index == 24
    data.extend(struct.pack(">QI", index * 500000 // fps, 0))
    return bytes(data)


def decode(source):
    return subprocess.check_output([
        "ffmpeg", "-v", "error", "-xerror", "-f", "hevc", "-i", "pipe:0",
        "-f", "framemd5", "pipe:1"], input=source, timeout=20).splitlines()


class NativeForward(unittest.TestCase):
    def test_bad_combinations(self):
        for args in ["--slice --qgc", "--udp --slice --native --qgc", "--udp --slice --probe",
                     "--udp --fixed --qgc", "--fixed --replay none --probe",
                     "--fixed --replay none --native --qgc", "--fixed --replay none --slice --check",
                     "--fixed --replay none --udp --qgc", "--fixed --replay none --check --fps 0",
                     "--paced --qgc", "--paced --udp --replay none --qgc", "--paced --udp --probe",
                     "--paced --udp --qgc --buffer-ms 101", "--udp --native --qgc --buffer-ms 30",
                     "--paced --udp --qgc --fps 0", "--paced --replay none --fixed --check",
                     "--paced --replay none --probe", "--paced --replay none --check --buffer-ms -1",
                     "--paced --replay none --qgc --buffer-ms 101", "--native --replay none --qgc --buffer-ms 30",
                     "--spread --qgc", "--spread --udp --replay none --qgc", "--spread --udp --qgc --buffer-ms 101",
                     "--spread --paced --udp --qgc",
                     "--probe --seconds 0", "--replay none --check", "--record none --qgc",
                     "--fine-poll --qgc", "--fine-poll --udp --qgc", "--fine-poll --replay none --probe",
                     "--timing-log x --udp --qgc", "--timing-log x --probe",
                     "--timing-log x --replay none --paced --qgc",
                     "--timing", "--timing --udp", "--timing --replay none --paced",
                     "--timing --replay none --qgc", "--timing --replay none --buffer-ms 101",
                     "--recommended --probe", "--recommended --replay none", "--recommended --live",
                     "--recommended --check", "--recommended --buffered", "--recommended --timing",
                     "--recommended --fixed", "--recommended --native --buffer-ms 20",
                     "--recommended --buffer-ms 101", "--recommended --paced --spread",
                     "--osd --qgc", "--osd --udp --qgc", "--osd --probe",
                     "--osd --replay none --paced --qgc", "--recommended --osd --replay none"]:
            self.assertEqual(subprocess.run([sys.executable, str(CLI), *args.split()],
                                           capture_output=True).returncode, 2)

    def test_shell(self):
        for mode in ["frame", "slice", "paced", "spread", None]:
            args = argparse.Namespace(sender=mode, probe=not mode, record=True, seconds=10, fps=60, buffer_ms=20,
                                      fine_poll=mode == "slice", timing_log=Path("x") if mode == "paced" else None)
            cmd = shlex.split(vrx["sender_command"](args, 5600, 12345))
            self.assertEqual("-fine-poll" in cmd, mode == "slice")
            self.assertEqual("-timing-log" in cmd, mode == "paced")
            self.assertEqual(cmd[4:6], ["12345", "5600" if mode else "0"])
            self.assertEqual(cmd[cmd.index("-mode")+1], mode or "probe")
            self.assertEqual(cmd[cmd.index("-capture")+1], CLI.with_suffix(".sh").read_text())
            self.assertEqual("-buffer-ms" in cmd, mode in ("paced", "spread"))
            if mode in ("paced", "spread"):
                self.assertEqual(cmd[cmd.index("-buffer-ms")+1], "20")
            self.assertNotIn("ffmpeg", cmd[2])
            subprocess.run(["sh", "-n", "-c", cmd[2]], check=True)

    @unittest.skipUnless(shutil.which("go") and shutil.which("ffmpeg"), "requires Go and FFmpeg")
    def test_roundtrip(self):
        if b"libx265" not in subprocess.check_output(["ffmpeg", "-hide_banner", "-encoders"]):
            self.skipTest("requires libx265")
        with tempfile.TemporaryDirectory() as tmp:
            helper = Path(tmp) / "sender"
            vrx["build_sender"](helper, True, host=True)
            path = Path(tmp) / "sample.fpv"
            for fps in [60, 100]:
                source = encode(fps)
                path.write_bytes(sample(source, fps))
                frames = decode(source)
                self.assertEqual(sum(row.startswith(b"0,") for row in frames), 12)
                # Each mode at the rate it is told, then at the one it reads
                # from the sample's own headers (0; a fixed rate is always told).
                for mode, rate in [(mode, rate) for mode in ["frame", "slice", "fixed", "paced", "spread"]
                                   for rate in (fps, 0) if rate or mode != "fixed"]:
                    result = subprocess.run([str(helper), "-mode", mode, "-fps", str(rate),
                                             "-replay", str(path)], capture_output=True, timeout=10)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(b"Camera: %d fps\n" % fps in result.stderr, rate == 0)
                    self.assertNotIn(b"Camera says", result.stderr)
                    self.assertIn(b"frames=12 slices=24 numbered=24 multi=12 same-read=0/12", result.stderr)
                    self.assertIn(b"p50=8.33" if fps == 60 else b"p50=5.00", result.stderr)
                    self.assertIn(b"gaps=0 bad=0 dropped=0 sent=12", result.stderr)
                    if mode in ("fixed", "paced", "spread"):
                        # Sent a picture apart at the camera's rate: at 60 for
                        # the 100 fps sample, the mean would be over 12 ms.
                        mean = re.search(rb"Replay output: marker_interval_ms n=11 mean=([0-9.]+)", result.stderr)
                        self.assertIsNotNone(mean, result.stderr)
                        self.assertAlmostEqual(float(mean.group(1)), 1000 / fps, delta=1.5)
                    if mode in ("paced", "spread"):
                        self.assertIn(b"Replay buffer: n=12 limit_ms=30", result.stderr)
                    rtp = io.BytesIO(result.stdout)
                    partial, annexb = bytearray(), bytearray()
                    seq = start = None
                    count = 0
                    while raw := rtp.read(2):
                        n = int.from_bytes(raw, "big")
                        self.assertTrue(14 <= n <= 1200)
                        packet = rtp.read(n)
                        version, flags, current, stamp, ssrc = struct.unpack(">BBHII", packet[:12])
                        if seq is None:
                            seq, start, stream = current, stamp, ssrc
                        self.assertEqual((version, flags & 127, current, ssrc), (128, 96, seq, stream))
                        # 90 kHz, by the capture stamps sample() wrote: a whole
                        # number of microseconds apart, across the stamp's wrap.
                        self.assertEqual((stamp-start) & 0xffffffff, (count*1000000//fps)*9//100)
                        seq = (seq+1) & 65535
                        count += flags >> 7
                        annexb.extend(vrx["receive_hevc"](packet, partial))
                    self.assertFalse(partial)
                    self.assertEqual(count, 12)
                    self.assertEqual(decode(annexb), frames)
            # Told a rate the camera contradicts, the sender keeps it and says so.
            result = subprocess.run([str(helper), "-mode", "frame", "-fps", "60", "-replay", str(path)],
                                    capture_output=True, timeout=10)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn(b"Camera says 100 fps: -fps 60 is in use\n", result.stderr)
            self.assertNotIn(b"Camera: ", result.stderr)
            for mode in ["fixed", "timing"]:
                result = subprocess.run([str(helper), "-mode", mode, "-fps", "0", "-replay", str(path)],
                                        capture_output=True, timeout=10)
                self.assertEqual((result.returncode, result.stderr), (1, b"%s mode requires -fps\n" % mode.encode()))

    @unittest.skipUnless(shutil.which("go"), "requires Go")
    def test_probe_upload_and_replay(self):
        # Run the launcher, helper, capture trap, SSH stdin lifetime and
        # recording path locally. Only substitute the CPU and camera script.
        import os
        from unittest.mock import patch

        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            raw = folder / "raw"
            original = sample((b"\0\0\1\x26\1\x80\x21" + b"\0\0\1\x26\1\x40\x22") * 12, 60)
            stream = io.BytesIO(original[8:])
            with raw.open("wb") as out:
                while record := stream.read(12):
                    out.write(stream.read(struct.unpack(">QI", record)[1]))

            helper = folder / "rtp"
            vrx["build_sender"](helper, True, host=True)
            args = argparse.Namespace(sender=None, fps=60, probe=True, record=folder / "sample.fpv",
                                      seconds=1, host="root@192.168.3.1", fine_poll=False, timing_log=None)
            popen = subprocess.Popen

            def launch(cmd, **kwargs):
                self.assertEqual(cmd[0], "ssh")
                shell = shlex.split(cmd[-1])
                shell[2] = "uname() { echo aarch64; }\n" + shell[2].replace("/tmp/vrx-rtp.", str(folder / "vrx-rtp."))
                shell[shell.index("-capture")+1] = "trap 'echo done > stopped' EXIT; cat raw; sleep 20"
                return popen(shell, cwd=folder, env=dict(os.environ, SSH_CONNECTION="192.168.3.200 1234 192.168.3.1 22"), **kwargs)

            with patch.dict(vrx["direct_udp"].__globals__, build_sender=lambda path, native: shutil.copyfile(helper, path)), \
                    patch("subprocess.Popen", side_effect=launch):
                self.assertEqual(vrx["direct_udp"](args), 0)
                with self.assertRaisesRegex(ValueError, "already exists"):
                    vrx["direct_udp"](args)

            self.assertTrue((folder / "stopped").exists())
            self.assertFalse(list(folder.glob("vrx-rtp.*")))
            self.assertEqual(args.record.stat().st_mode & 0o077, 0)
            result = subprocess.run([str(helper), "-replay", str(args.record)], capture_output=True,
                                    check=True, timeout=10)
            self.assertIn(b"frames=12 slices=24", result.stderr)


class PacedLive(unittest.TestCase):
    def launch(self, *options):
        """The sender's arguments on the VRX for a live command line."""
        import os
        from unittest.mock import patch

        # Run the real CLI and shell launcher. Replace only the cross-compiled
        # executable and SSH transport so the test can inspect its final argv.
        helper = b"#!/bin/sh\nprintf '%s\\0' \"$@\"\n"

        def build(cmd, **kwargs):
            self.assertEqual(cmd[:2], ["go", "build"])
            self.assertEqual(cmd[-1], ".")
            Path(cmd[cmd.index("-o")+1]).write_bytes(helper)

        with patch.object(sys, "argv", [str(CLI), *options]), patch("subprocess.run", side_effect=build), \
                patch("subprocess.Popen", side_effect=StopIteration) as ssh:
            with self.assertRaises(StopIteration):
                runpy.run_path(str(CLI), run_name="__main__")
        cmd = ssh.call_args.args[0]
        self.assertEqual(cmd[0], "ssh")
        shell = shlex.split(cmd[-1])
        with tempfile.TemporaryDirectory() as tmp:
            shell[2] = "uname() { echo aarch64; }\n" + shell[2].replace("/tmp/vrx-rtp.", tmp + "/vrx-rtp.")
            env = dict(os.environ, SSH_CONNECTION="192.168.3.200 1234 192.168.3.1 22")
            result = subprocess.run(shell, input=helper, capture_output=True, check=True, env=env)
            self.assertFalse(list(Path(tmp).iterdir()))
        return result.stdout.decode().split("\0")

    def test_live_paced_launch(self):
        for limit in [None, 0, 20, 45]:
            options = ["--udp", "--paced", "--qgc", "--fps", "60"]
            if limit is not None:
                options.extend(["--buffer-ms", str(limit)])
            args = self.launch(*options)
            self.assertEqual(args[:4], ["-mode", "paced", "-fps", "60"])
            self.assertEqual(args[-5:], ["-buffer-ms", str(30 if limit is None else limit),
                                         "-dest", "192.168.3.200:5600", ""])

    def test_recommended(self):
        # The preset is the long command line, argument for argument.
        # No --fps: the sender reads the rate from the camera's headers.
        args = self.launch("--recommended")
        self.assertEqual(args[:4], ["-mode", "spread", "-fps", "0"])
        self.assertEqual(args[-6:], ["-buffer-ms", "60", "-fine-poll", "-dest", "192.168.3.200:5600", ""])
        self.assertEqual(args, self.launch("--udp", "--spread", "--buffer-ms", "60", "--qgc", "--fine-poll"))
        # Naming what it already implies changes nothing.
        self.assertEqual(args, self.launch("--recommended", "--qgc", "--udp", "--fine-poll", "--spread"))
        # A sender, a limit or a frame rate named beside it replaces that part only.
        for extra, long in [
                (["--buffer-ms", "40"], ["--udp", "--spread", "--buffer-ms", "40", "--qgc", "--fine-poll"]),
                (["--buffer-ms", "0"], ["--udp", "--spread", "--buffer-ms", "0", "--qgc", "--fine-poll"]),
                (["--paced"], ["--udp", "--paced", "--buffer-ms", "60", "--qgc", "--fine-poll"]),
                (["--native"], ["--udp", "--native", "--qgc", "--fine-poll"]),
                (["--slice"], ["--udp", "--slice", "--qgc", "--fine-poll"]),
                (["--fps", "120"], ["--udp", "--spread", "--buffer-ms", "60", "--qgc", "--fine-poll",
                                    "--fps", "120"]),
                (["--timing-log", "x"], ["--udp", "--spread", "--buffer-ms", "60", "--qgc", "--fine-poll",
                                         "--timing-log", "x"])]:
            with self.subTest(extra=extra):
                self.assertEqual(self.launch("--recommended", *extra), self.launch(*long))
        # --osd: the receiver's HUD too, to the viewer's TCP port on the same Mac.
        with_hud = self.launch("--recommended", "--osd")
        self.assertEqual(with_hud[-5:], ["-osd-port", "5602", "-dest", "192.168.3.200:5600", ""])
        self.assertEqual(with_hud[:-5] + with_hud[-3:], args)


class PacedReplay(unittest.TestCase):
    def test_replay_arguments(self):
        from unittest.mock import patch
        for mode, limit, fps in [("paced", None, 60), ("paced", 0, 60), ("paced", 10, 60), ("paced", 45, 60),
                                 ("spread", None, 60), ("spread", 35, 60),
                                 # Left out, the recording's own headers say the rate (0);
                                 # a fixed rate has none to read and assumes 60.
                                 ("paced", 20, None), ("spread", 35, None), ("fixed", None, None)]:
            argv = [str(CLI), "--replay", "flight.fpv", f"--{mode}", "--qgc"]
            if fps is not None:
                argv.extend(["--fps", str(fps)])
            if limit is not None:
                argv.extend(["--buffer-ms", str(limit)])
            with patch.object(sys, "argv", argv), patch("subprocess.run") as run:
                run.return_value.returncode = 0
                with self.assertRaises(SystemExit) as exit_code:
                    runpy.run_path(str(CLI), run_name="__main__")
                self.assertEqual(exit_code.exception.code, 0)
                command = run.call_args.args[0]
                rate = "60" if fps or mode == "fixed" else "0"
                buffer = [] if mode == "fixed" else ["-buffer-ms", str(30 if limit is None else limit)]
                self.assertEqual(command[1:], [
                    "-replay", "flight.fpv", "-fps", rate, "-mode", mode, *buffer, "-dest", "127.0.0.1:5600"])


    def test_timing_arguments(self):
        from unittest.mock import patch
        for limit in [None, 0, 45, 100]:
            argv = [str(CLI), "--replay", "flight.fpv", "--timing"]
            if limit is not None:
                argv.extend(["--buffer-ms", str(limit)])
            with patch.object(sys, "argv", argv), patch("subprocess.run") as run:
                run.return_value.returncode = 0
                with self.assertRaises(SystemExit) as exit_code:
                    runpy.run_path(str(CLI), run_name="__main__")
                self.assertEqual(exit_code.exception.code, 0)
                # The build, then the comparison: nothing is sent or decoded.
                self.assertEqual(run.call_count, 2)
                self.assertEqual(run.call_args.args[0][1:], [
                    "-replay", "flight.fpv", "-fps", "60", "-mode", "timing", "-buffer-ms",
                    str(30 if limit is None else limit)])


class PictureEnd(unittest.TestCase):
    @unittest.skipUnless(shutil.which("ffmpeg"), "requires FFmpeg")
    def test_delimiters_do_not_change_the_pictures(self):
        if b"libx265" not in subprocess.check_output(["ffmpeg", "-hide_banner", "-encoders"]):
            self.skipTest("requires libx265 to generate a short sample")
        end = vrx["PICTURE_END"]
        self.assertEqual((end[4] >> 1, end[5]), (35, 1))  # access unit delimiter, temporal id 0
        source = encode(60)
        pictures, current, started = [], b"", False
        for nal in source.replace(b"\0\0\0\1", b"\0\0\1").split(b"\0\0\1")[1:]:
            vcl = nal[0] >> 1 < 32
            if started and (not vcl or nal[2] & 0x80):
                pictures.append(current)
                current, started = b"", False
            current += b"\0\0\0\1" + nal
            started = started or vcl
        pictures.append(current)
        self.assertEqual(len(pictures), 12)
        self.assertEqual(decode(b"".join(picture + end for picture in pictures)), decode(source))


class TimingLog(unittest.TestCase):
    def test_saved_even_when_cut_short(self):
        with tempfile.TemporaryDirectory() as tmp:
            for name, body, pictures in [
                    ("whole", b"FPVTIMING1\n0\t1\t1\t4\t0\n9\t2\t0\t4\t9\n", 2),
                    ("cut", b"FPVTIMING1\n0\t1\t1\t4\t0\n9\t2\t0", 1),
                    ("empty", b"FPVTIMING1\n", 0), ("nothing", b"", 0), ("other", b"FPVRAW1\n", 0)]:
                path = Path(tmp) / name
                with tempfile.NamedTemporaryFile(dir=tmp) as output:
                    output.write(body)
                    self.assertEqual(vrx["save_timing_log"](output, path), pictures)
                self.assertEqual(path.exists(), pictures > 0)
                if pictures:
                    self.assertEqual(path.read_bytes(), body)


class FakeKestrel(threading.Thread):
    """kestrel-gnd's on-demand dump, as radio/ar8030_link.cpp writes it.

    Video arrives whether or not it is dumped: here, consecutive 32-bit
    numbers. A request is looked for at intervals. One closes the current
    file and sets the name the next write opens, truncating. A radio
    reconnect closes the file too, and the next write appends by name.

    pause: (after, for) seconds from the first dump. The Air Unit is off:
    no video is read, so nothing happens at all, a request is not looked
    for, and the link's reconnect has closed the dump by the time it is back.
    """

    def __init__(self, folder, reconnect_after=None, pause=None, late=0):
        super().__init__(daemon=True)
        self.folder, self.reconnect_after, self.pause = Path(folder), reconnect_after, pause
        self.late = late  # seconds before the Air Unit is on at all
        self.stop, self.created, self.reopened = threading.Event(), 0, 0
        self.paused = 0

    def run(self):
        number = written = 0
        dump = dumping = None
        checked = until = first = 0
        self.stop.wait(self.late)
        while not self.stop.is_set():
            now = time.monotonic()
            if self.pause and first and not self.paused and now - first >= self.pause[0]:
                self.stop.wait(self.pause[1])
                self.paused = 1
                if dump:
                    dump.close()
                    dump = None
                continue
            if now - checked >= .1:
                checked = now
                request = self.folder / "vdump.req"
                if request.exists():
                    seconds = int(request.read_text())
                    request.unlink()
                    if dump:
                        dump.close()
                        dump = None
                    (self.folder / "vdump.ps").write_bytes(b"PS")
                    dumping, written, until = self.folder / "vdump.bin", 0, now + seconds
            if until and now >= until:
                if dump:
                    dump.close()
                dump = dumping = until = None
            if dump and self.reconnect_after and not self.reopened and now - first >= self.reconnect_after:
                dump.close()
                dump = None
                self.reopened = 1
            data = b"".join(struct.pack(">I", number + i) for i in range(64))
            number += 64
            if dumping:
                if not dump:
                    # stdio's block buffer: the tail of a write waits for the next.
                    dump = open(dumping, "ab" if written else "wb", buffering=4096)
                    self.created += not written
                    first = first or now
                dump.write(data)
                written += len(data)
            time.sleep(.001)
        if dump:
            dump.close()


class CaptureScript(unittest.TestCase):
    """vrx-hevc.sh against a stand-in for kestrel-gnd: every byte once, in order."""

    def capture(self, follow, reconnect_after=None, seconds=5, pause=None, prepare=None, refused=False,
                late=0, patience=None, wait_start=False):
        """Run the script for some seconds, or (refused) until it gives up at the start.

        late: the Air Unit comes on that long after the capture starts.
        patience: rounds the script waits at the start before it says so, in
        place of its 2000 (some 20 s on the receiver), and twice that before
        it gives up. wait_start: as vrx-rtp sets it for -osd-port."""
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            box, shims = tmp / "tmp", tmp / "bin"
            box.mkdir()
            shims.mkdir()
            if prepare:
                prepare(box)
            # The default reader times its three seconds by /proc/uptime,
            # which only Linux has: a file kept at the clock stands in.
            uptime, ticking = tmp / "uptime", threading.Event()

            def tick():
                while not ticking.is_set():
                    (tmp / "uptime.next").write_text(f"{time.monotonic():.2f} 0\n")
                    os.replace(tmp / "uptime.next", uptime)
                    ticking.wait(.05)
            tick_once = threading.Thread(target=tick, daemon=True)
            (tmp / "uptime.next").write_text(f"{time.monotonic():.2f} 0\n")
            os.replace(tmp / "uptime.next", uptime)
            tick_once.start()
            self.addCleanup(ticking.set)
            for name, body in {"pidof": "echo 1", "strings": "echo /tmp/vdump.req", "usleep": "sleep 0.005",
                               "df": "echo 'Filesystem 1K-blocks Used Available'; echo 'tmpfs 1 1 9999999'"}.items():
                (shims / name).write_text(f"#!/bin/sh\n{body}\n")
                (shims / name).chmod(0o755)
            script = CLI.with_suffix(".sh").read_text()
            self.assertEqual(script.count("cd /tmp\n"), 1)
            script = script.replace("cd /tmp\n", f"cd {shlex.quote(str(box))}\n")
            self.assertEqual(script.count("/proc/uptime"), 4)
            script = script.replace("/proc/uptime", shlex.quote(str(uptime)))
            if patience:
                for old, new in [("limit=2000\n", f"limit={patience}\n"), ('-eq 2000 ]', f'-eq {patience} ]'),
                                 ("limit=4000\n", f"limit={2 * patience}\n")]:
                    self.assertEqual(script.count(old), 1, old)
                    script = script.replace(old, new)
            env = dict(os.environ, PATH=f"{shims}{os.pathsep}{os.environ['PATH']}")
            env.pop("VRX_FOLLOW", None)
            env.pop("VRX_WAIT_START", None)
            if wait_start:
                env["VRX_WAIT_START"] = "1"
            if follow:
                env["VRX_FOLLOW"] = str(tmp / "rtp")
                vrx["build_sender"](tmp / "rtp", True, host=True)
            kestrel = FakeKestrel(box, reconnect_after, pause, late)
            kestrel.start()
            reader = subprocess.Popen(["sh", "-c", script], env=env, stdout=subprocess.PIPE,
                                      stderr=subprocess.PIPE, start_new_session=True)
            output = bytearray()
            collect = threading.Thread(target=lambda: output.extend(reader.stdout.read()), daemon=True)
            collect.start()
            try:
                if refused:
                    self.assertEqual(reader.wait(timeout=10), 1)
                else:
                    time.sleep(seconds)
                    self.assertIsNone(reader.poll(), "the capture stopped by itself")
            finally:
                if reader.poll() is None:
                    os.killpg(reader.pid, 15)
                reader.wait(timeout=5)
                kestrel.stop.set()
                kestrel.join(timeout=5)
            collect.join(timeout=5)
            errors = self.errors = reader.stderr.read().decode()
            reader.stdout.close()
            reader.stderr.close()
            ticking.set()
            self.left = {str(p.relative_to(box)): p.read_bytes() for p in box.rglob("*") if p.is_file()}
            if not refused:
                # The script's own files are gone. kestrel may have written one more.
                self.assertEqual({p.name for p in box.iterdir()} - {"vdump.bin", "vdump.ps"}, set(), errors)
            return bytes(output), kestrel

    def check(self, output, kestrel, seconds):
        self.assertEqual(output[:2], b"PS")
        numbers = struct.unpack(f">{(len(output) - 2) // 4}I", output[2:2 + (len(output) - 2) // 4 * 4])
        self.assertGreater(len(numbers), 64 * 400 * (seconds - 2))
        breaks = [i for i in range(1, len(numbers)) if numbers[i] != numbers[i - 1] + 1]
        self.assertEqual(breaks, [], f"lost or repeated data at {breaks[:3]} of {len(numbers)}")
        self.assertGreaterEqual(kestrel.created, 2, "no rotation in this run")

    @unittest.skipUnless(shutil.which("go"), "requires Go")
    def test_follow_across_rotation_and_reconnect(self):
        output, kestrel = self.capture(True, reconnect_after=1.5, seconds=6)
        self.assertEqual(kestrel.reopened, 1)
        self.check(output, kestrel, 6)

    def test_default_reader_across_rotation(self):
        output, kestrel = self.capture(False, seconds=5)
        self.check(output, kestrel, 5)
        self.assertNotIn("stopped", self.errors)

    # A battery change: the Air Unit is off for longer than the 10 s the
    # capture used to wait. The session goes on, says so, and loses nothing
    # either side.
    def battery_change(self, follow):
        output, kestrel = self.capture(follow, seconds=17, pause=(1.5, 12))
        self.assertEqual(kestrel.paused, 1)
        self.check(output, kestrel, 17 - 12)
        said = [line for line in self.errors.splitlines() if "Air Unit" in line]
        self.assertEqual(said, ["Waiting for video from the Air Unit...",
                                "Video from the Air Unit stopped. Waiting for it to return. Ctrl+C ends the session.",
                                "Video from the Air Unit is back."], self.errors)

    # A capture that was killed outright left its lock, a request and a dump.
    # Its process is gone, so the next capture clears them and runs.
    def test_what_a_killed_capture_left_is_cleared(self):
        gone = subprocess.Popen(["true"])
        gone.wait()

        def left(box):
            (box / "vrx-hevc.lock").mkdir()
            (box / "vrx-hevc.lock" / "pid").write_text(f"{gone.pid}\n")
            (box / "vrx-hevc.lock" / "request").write_text("6\n")
            (box / "vdump.bin").write_bytes(b"OLD!" * 64)
            (box / "vdump.ps").write_bytes(b"old")
        output, kestrel = self.capture(False, seconds=5, prepare=left)
        self.check(output, kestrel, 5)
        self.assertIn(f"Clearing what a capture that ended abnormally (process {gone.pid}) left in /tmp", self.errors)

    # One that is still running is another matter, and so is a lock that does
    # not say whose it is: nothing is touched.
    def test_another_capture_is_left_alone(self):
        for pid, said in [(f"{os.getpid()}\n", f"Another capture is running on the receiver (process {os.getpid()})"),
                          (None, "does not say whose it is"), ("soon\n", "does not say whose it is")]:
            def taken(box):
                (box / "vrx-hevc.lock").mkdir()
                (box / "vrx-hevc.lock" / "request").write_text("6\n")
                if pid:
                    (box / "vrx-hevc.lock" / "pid").write_text(pid)
            with self.subTest(pid=pid):
                output, kestrel = self.capture(False, prepare=taken, refused=True)
                self.assertEqual(output, b"")
                self.assertIn(said, self.errors)
                self.assertEqual(self.left, {"vrx-hevc.lock/request": b"6\n", **({"vrx-hevc.lock/pid": pid.encode()} if pid else {})})

    # The Air Unit is not on when the capture starts. Without a HUD to show
    # the capture gives up, as it did; with one (VRX_WAIT_START) it says so
    # once and waits, and the video is all there when it comes.
    def test_no_air_unit_at_the_start_ends_the_capture(self):
        output, kestrel = self.capture(False, refused=True, late=60, patience=40)
        self.assertEqual(output, b"")
        self.assertIn("Capture request still pending", self.errors)
        self.assertIn("No video: kestrel-gnd did not consume /tmp/vdump.req.", self.errors)

    def test_with_a_hud_the_start_waits_for_the_air_unit(self):
        output, kestrel = self.capture(False, seconds=14, late=6, patience=40, wait_start=True)
        self.check(output, kestrel, 14 - 6)
        said = [line for line in self.errors.splitlines() if "Air Unit" in line]
        self.assertEqual(said, ["Waiting for video from the Air Unit...",
                                "No video from the Air Unit yet. The HUD and the menu work meanwhile. "
                                "Waiting for it. Ctrl+C ends the session."], self.errors)

    @unittest.skipUnless(shutil.which("go"), "requires Go")
    def test_follow_across_a_battery_change(self):
        self.battery_change(True)

    def test_default_reader_across_a_battery_change(self):
        self.battery_change(False)


class RecordingValidation(unittest.TestCase):
    def test_long_probe(self):
        args = argparse.Namespace(sender=None, fps=60, probe=True, record=Path("flight.fpv"), seconds=120,
                                  fine_poll=False, timing_log=None)
        cmd = shlex.split(vrx["sender_command"](args, 5600, 12345))
        self.assertEqual(cmd[cmd.index("-seconds")+1], "120")
        self.assertIn("-record", cmd)
        data = (b"FPVRAW1\n" + struct.pack(">QI", 0, 3) + b"one"
                + struct.pack(">QI", 119990000, 3) + b"two" + struct.pack(">QI", 119990000, 0))
        self.assertEqual(vrx["recording_summary"](io.BytesIO(data)), (119.99, len(data)))

    def test_incomplete_or_invalid_recording(self):
        first = b"FPVRAW1\n" + struct.pack(">QI", 10, 3) + b"abc"
        end = struct.pack(">QI", 10, 0)
        for data in (b"", b"FPVRAW1\n" + end, first, first[:-1], first + end[:-1],
                     first + end + b"extra", first + struct.pack(">QI", 9, 0),
                     first + struct.pack(">QI", 20, 65537) + bytes(65537) + end):
            with self.assertRaises(ValueError):
                vrx["recording_summary"](io.BytesIO(data))


class ReplayValidation(unittest.TestCase):
    @staticmethod
    def packet(stamp, marker):
        payload = struct.pack(">BBHII", 128, 96 | (128 if marker else 0), 0, stamp, 123)
        payload += b"\x26\x01\x80\x55"
        return struct.pack(">H", len(payload)) + payload

    def test_unmarked_bytes_do_not_reach_decoder(self):
        video = io.BytesIO()
        packets = self.packet(1, False) + self.packet(2, True) + self.packet(3, False)
        from contextlib import redirect_stderr
        with redirect_stderr(io.StringIO()) as log:
            self.assertEqual(vrx["replay_pictures"](io.BytesIO(packets), video), (1, 1))
        self.assertIn("end of recording", log.getvalue())
        self.assertEqual(video.getvalue(), b"\0\0\0\1\x26\x01\x80\x55")

    def test_exit_zero_is_not_enough(self):
        from contextlib import redirect_stderr
        from unittest.mock import patch

        # A decoder can report a missing reference or emit fewer frames
        # than the marker count, yet still terminate with exit code zero.
        popen = subprocess.Popen
        cmd = [sys.executable, "-c", f"import sys; sys.stdout.buffer.write({self.packet(1, True)!r})"]
        for decoded, message in [(0, ""), (1, "Missing reference")]:
            def simulate(argv, **kwargs):
                if argv[0] == "ffmpeg":
                    argv = [sys.executable, "-c", "import sys; sys.stdin.buffer.read(); "
                            f"print('frame={decoded}'); sys.stderr.write({message!r})"]
                return popen(argv, **kwargs)

            with patch("subprocess.Popen", side_effect=simulate), redirect_stderr(io.StringIO()):
                with self.assertRaisesRegex(ValueError, f"{decoded} decoded, 1 RTP markers"):
                    vrx["check_replay"](cmd)
