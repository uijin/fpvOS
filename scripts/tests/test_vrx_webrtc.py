"""Local-only checks for the VRX deployment and the HEVC timing filter."""
from pathlib import Path
import re
import runpy
import shlex
import shutil
import subprocess
import tempfile
import unittest

HERE = Path(__file__).resolve().parents[1] / "vrx-webrtc"
deploy = runpy.run_path(str(HERE / "deploy.py"))


class WebRTCInstall(unittest.TestCase):
    def test_bad_release(self):
        with tempfile.TemporaryDirectory() as tmp:
            candidate = Path(tmp) / deploy["NAME"]
            candidate.write_bytes(b"truncated")
            with self.assertRaisesRegex(ValueError, "checksum"):
                deploy["unpack_server"](candidate, Path(tmp))

    def test_install_and_rollback(self):
        # Run the real installation shell flow against a disposable root, with
        # stub binaries. No SSH connection, network listener or system writes.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            stage = root / "files"
            stage.mkdir()
            (root / "etc/init.d").mkdir(parents=True)
            (root / "opt").mkdir()
            (root / "tmp").mkdir()
            for name in ["viewer", "strip", "mediamtx", "S85fpvos-webrtc"]:
                (stage / name).write_text("#!/bin/sh\nexit 0\n")
            (stage / "LICENSE").write_text("license\n")
            (stage / "fps").write_text("100\n")
            archive = root / "package.tar"
            script = (HERE / "device.sh").read_text()
            script = script.replace("/opt", str(root / "opt")).replace("/etc/init.d", str(root / "etc/init.d"))
            script = script.replace("log=/tmp/", f"log={root}/tmp/")
            script = script[:script.index('        [ "$(uname')] + script[script.index('        [ "$1" = install'):]
            script = script.replace("sleep 2", ":")
            self.assertNotIn('dir=/opt/', script)
            self.assertIn(f'dir={root}/opt/fpvos-webrtc', script)
            self.assertIn(f'init={root}/etc/init.d/S85fpvos-webrtc', script)

            def execute(action):
                with archive.open("rb") as src:
                    return subprocess.run(["sh", "-c", script, "device", action, "1"],
                                          stdin=src, capture_output=True, text=True)

            dest = root / "opt/fpvos-webrtc"
            init = root / "etc/init.d/S85fpvos-webrtc"
            deploy["bundle"](stage, archive)
            result = execute("install")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue(init.is_file())
            self.assertTrue((dest / "mediamtx").is_file())
            self.assertNotEqual(execute("install").returncode, 0)
            original = (dest / "mediamtx").stat().st_ino
            (dest / "fps").write_text("60\n")
            for name in ["mediamtx", "LICENSE", "fps", "SHA256SUMS"]:
                (stage / name).unlink()
            (stage / "mediamtx.yml").write_text("new\n")
            deploy["bundle"](stage, archive)
            result = execute("update")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((dest / "fps").read_text(), "60\n")
            self.assertEqual((dest / "mediamtx.yml").read_text(), "new\n")
            self.assertEqual((dest / "mediamtx").stat().st_ino, original)
            subprocess.run(["sha256sum", "-c", "SHA256SUMS"], cwd=dest, check=True, capture_output=True)
            (stage / "SHA256SUMS").unlink()
            (stage / "viewer").write_text("#!/bin/sh\nexit 1\n")
            (stage / "fps").write_text("100\n")
            deploy["bundle"](stage, archive)
            result = execute("update")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Rolling back", result.stderr)
            self.assertEqual((dest / "fps").read_text(), "60\n")
            self.assertEqual((dest / "viewer").read_text(), "#!/bin/sh\nexit 0\n")
            self.assertEqual(list((root / "opt").iterdir()), [dest])
            self.assertEqual(execute("remove").returncode, 0)
            self.assertFalse(init.exists())
            self.assertFalse(dest.exists())

            (stage / "SHA256SUMS").unlink()
            (stage / "mediamtx").write_text("#!/bin/sh\nexit 0\n")
            deploy["bundle"](stage, archive)
            result = execute("install")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Rolling back", result.stderr)
            self.assertFalse(init.exists())
            self.assertFalse(dest.exists())

    @unittest.skipUnless(shutil.which("ffmpeg"), "FFmpeg not installed")
    def test_timestamps(self):
        if b"libx265" not in subprocess.check_output(["ffmpeg", "-hide_banner", "-encoders"]):
            self.skipTest("needs libx265")
        for width, height, fps in [(1280, 720, 60), (1280, 720, 100), (1920, 1080, 60)]:
            source = subprocess.check_output([
                "ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i",
                f"testsrc2=size={width}x{height}:rate={fps}", "-frames:v", "12",
                "-c:v", "libx265", "-preset", "ultrafast", "-x265-params",
                "bframes=0:log-level=error", "-f", "hevc", "pipe:1"], timeout=30)
            # Stress the cached + in-band VPS/SPS/PPS case without opening sockets.
            params = b"".join(b"\0\0\1" + n for n in re.split(rb"\x00\x00\x00?\x01", source)
                              if n and n[0] >> 1 in (32, 33, 34))
            self.assertTrue(params)
            cmd = (HERE / "viewer.go").read_text().split("| ffmpeg ", 1)[1].split(chr(96), 1)[0]
            args = shlex.split(cmd.replace("\\\n", "").replace("$1", str(fps)))
            url = "rtp://127.0.0.1:5602?pkt_size=1200"
            self.assertTrue(args[-1].endswith("]" + url))
            self.assertEqual(args[args.index("-c:v") + 1], "copy")
            args[-1] = args[-1].replace("]" + url, ":pkt_size=1200]video.rtp")
            with tempfile.TemporaryDirectory() as tmp:
                output = subprocess.check_output(["ffmpeg", *args], input=params * 20 + source,
                                                 cwd=tmp, timeout=10)
                self.assertNotIn(b"SDP:", output)
                data = (Path(tmp) / "video.rtp").read_bytes()
            stamps = [int.from_bytes(m[1], "big") for m in re.finditer(
                rb"\x80\xe0..(....)" + re.escape(data[8:12]), data, re.DOTALL)]
            self.assertEqual(len(stamps), 12)
            self.assertEqual([(ts - stamps[0]) % 2**32 for ts in stamps],
                             [i * 90000 // fps for i in range(12)])
