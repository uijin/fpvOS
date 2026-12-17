"""Exercise the VRX senders over recorded AR8030 reads without USB or UDP."""
import argparse
import io
from pathlib import Path
import re
import runpy
import shlex
import shutil
import struct
import subprocess
import sys
import tempfile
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
                     "--paced --udp --qgc --buffer-ms 46", "--udp --native --qgc --buffer-ms 30",
                     "--paced --udp --qgc --fps 0", "--paced --replay none --fixed --check",
                     "--paced --replay none --probe", "--paced --replay none --check --buffer-ms -1",
                     "--paced --replay none --qgc --buffer-ms 46", "--native --replay none --qgc --buffer-ms 30",
                     "--probe --seconds 0", "--replay none --check", "--record none --qgc"]:
            self.assertEqual(subprocess.run([sys.executable, str(CLI), *args.split()],
                                           capture_output=True).returncode, 2)

    def test_shell(self):
        for mode in ["frame", "slice", "paced", None]:
            args = argparse.Namespace(sender=mode, probe=not mode, record=True, seconds=10, fps=60, buffer_ms=20)
            cmd = shlex.split(vrx["sender_command"](args, 5600, 12345))
            self.assertEqual(cmd[4:6], ["12345", "5600" if mode else "0"])
            self.assertEqual(cmd[cmd.index("-mode")+1], mode or "probe")
            self.assertEqual(cmd[cmd.index("-capture")+1], CLI.with_suffix(".sh").read_text())
            self.assertEqual("-buffer-ms" in cmd, mode == "paced")
            if mode == "paced":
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
                for mode in ["frame", "slice", "fixed", "paced"]:
                    result = subprocess.run([str(helper), "-mode", mode, "-fps", str(fps),
                                             "-replay", str(path)], capture_output=True, timeout=10)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn(b"frames=12 slices=24 numbered=24 multi=12 same-read=0/12", result.stderr)
                    self.assertIn(b"p50=8.33" if fps == 60 else b"p50=5.00", result.stderr)
                    self.assertIn(b"gaps=0 bad=0 dropped=0 sent=12", result.stderr)
                    if mode in ("fixed", "paced"):
                        self.assertIn(b"Replay output: marker_interval_ms n=11", result.stderr)
                    if mode == "paced":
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
                        self.assertEqual((stamp-start) & 0xffffffff, count*90000//fps)
                        seq = (seq+1) & 65535
                        count += flags >> 7
                        annexb.extend(vrx["receive_hevc"](packet, partial))
                    self.assertFalse(partial)
                    self.assertEqual(count, 12)
                    self.assertEqual(decode(annexb), frames)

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
                                      seconds=1, host="root@192.168.3.1")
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
    def test_live_paced_launch(self):
        import os
        from unittest.mock import patch

        # Run the real CLI and shell launcher. Replace only the cross-compiled
        # executable and SSH transport so the test can inspect its final argv.
        helper = b"#!/bin/sh\nprintf '%s\\0' \"$@\"\n"

        def build(cmd, **kwargs):
            self.assertEqual(cmd[:2], ["go", "build"])
            self.assertEqual(cmd[-1], ".")
            Path(cmd[cmd.index("-o")+1]).write_bytes(helper)

        for limit in [None, 0, 20, 45]:
            argv = [str(CLI), "--udp", "--paced", "--qgc", "--fps", "60"]
            if limit is not None:
                argv.extend(["--buffer-ms", str(limit)])
            with patch.object(sys, "argv", argv), patch("subprocess.run", side_effect=build), \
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
            args = result.stdout.decode().split("\0")
            self.assertEqual(args[:4], ["-mode", "paced", "-fps", "60"])
            self.assertEqual(args[-5:], ["-buffer-ms", str(30 if limit is None else limit),
                                         "-dest", "192.168.3.200:5600", ""])


class PacedReplay(unittest.TestCase):
    def test_replay_arguments(self):
        from unittest.mock import patch
        for limit in [None, 0, 10, 45]:
            argv = [str(CLI), "--replay", "flight.fpv", "--paced", "--qgc", "--fps", "60"]
            if limit is not None:
                argv.extend(["--buffer-ms", str(limit)])
            with patch.object(sys, "argv", argv), patch("subprocess.run") as run:
                run.return_value.returncode = 0
                with self.assertRaises(SystemExit) as exit_code:
                    runpy.run_path(str(CLI), run_name="__main__")
                self.assertEqual(exit_code.exception.code, 0)
                command = run.call_args.args[0]
                self.assertEqual(command[1:], [
                    "-replay", "flight.fpv", "-fps", "60", "-mode", "paced", "-buffer-ms",
                    str(30 if limit is None else limit), "-dest", "127.0.0.1:5600"])


class RecordingValidation(unittest.TestCase):
    def test_long_probe(self):
        args = argparse.Namespace(sender=None, fps=60, probe=True, record=Path("flight.fpv"), seconds=120)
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
