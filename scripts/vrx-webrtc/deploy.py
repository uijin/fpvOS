#!/usr/bin/env python3
"""Build on a Mac or Linux host and install the viewer over the VRX USB link."""
import argparse
import hashlib
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

HERE = Path(__file__).resolve().parent
VERSION = "v1.22.1"
NAME = f"mediamtx_{VERSION}_linux_arm64.tar.gz"
URL = f"https://github.com/bluenviron/mediamtx/releases/download/{VERSION}/{NAME}"
SHA256 = "8e87db9faa4f875a1edbae708cfc817ded30ea24a0a249a7f30ae46015d53bf7"
SSH = ["ssh", "-T", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=yes",
       "-o", "ServerAliveInterval=10", "root@192.168.3.1"]


def digest(path):
    with path.open("rb") as stream:
        h = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
        return h.hexdigest()


def unpack_server(archive, out):
    if digest(archive) != SHA256:
        raise ValueError(f"Unexpected checksum for {NAME}")
    with tarfile.open(archive, "r:gz") as release:
        for member in release:
            name = Path(member.name).name
            if name in ("mediamtx", "LICENSE") and member.isfile():
                with release.extractfile(member) as src, (out / name).open("wb") as dst:
                    shutil.copyfileobj(src, dst)
    if not (out / "mediamtx").is_file():
        raise ValueError("Missing MediaMTX executable")


def build_tools(out, fps):
    if fps not in (60, 100):
        raise ValueError("Use the actual Ascent 60 or 100 fps camera mode")
    env = dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="0", GOTOOLCHAIN="local",
               GOPROXY="off", GOWORK="off")
    for target, source in (("viewer", HERE / "viewer.go"), ("strip", HERE.parent / "vrx-strip.go")):
        subprocess.run(["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(out / target),
                        str(source)], env=env, check=True)
    shutil.copyfile(HERE.parent / "vrx-hevc.sh", out / "capture.sh")
    for name in ("mediamtx.yml", "S85fpvos-webrtc"):
        shutil.copyfile(HERE / name, out / name)
    (out / "fps").write_text(f"{fps}\n")


def bundle(out, dest):
    for name in ("viewer", "strip", "mediamtx", "S85fpvos-webrtc"):
        if (out / name).exists():
            (out / name).chmod(0o755)
    files = sorted(out.iterdir())
    manifest = out / "SHA256SUMS"
    manifest.write_text("".join(f"{digest(f)}  {f.name}\n" for f in files))
    with tarfile.open(dest, "w", format=tarfile.USTAR_FORMAT) as tar:
        for path in files + [manifest]:
            tar.add(path, arcname=path.name)


def device(action, archive=None):
    # Pass the script as an argument. stdin is reserved for the install tar.
    args = ["sh", "-c", (HERE / "device.sh").read_text(), "device", action]
    if archive is None:
        subprocess.run(SSH + [shlex.join(args)], check=True)
        return
    args.append(str(archive.stat().st_size // 1024 + 16384))
    with archive.open("rb") as stream:
        subprocess.run(SSH + [shlex.join(args)], stdin=stream, check=True)


def deploy_webrtc():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["check", "install", "update", "start", "stop", "restart", "status", "remove"])
    parser.add_argument("--fps", type=int, choices=[60, 100], help="Default 100 on install, preserve on update")
    parser.add_argument("--archive", type=Path, help=f"Use a local copy of {NAME}")
    args = parser.parse_args()
    if args.archive and args.action != "install":
        parser.error("--archive is only used for install")
    if args.action not in ("install", "update"):
        return device(args.action)
    device("check")
    with tempfile.TemporaryDirectory(prefix="vrx-webrtc-") as tmp:
        out = Path(tmp) / "files"
        out.mkdir()
        build_tools(out, args.fps or 100)
        if args.action == "install":
            archive = args.archive
            if archive is None:
                archive = Path(tmp) / NAME
                print(f"Downloading {URL}", flush=True)
                with urllib.request.urlopen(URL, timeout=60) as src, archive.open("wb") as dst:
                    shutil.copyfileobj(src, dst)
            unpack_server(archive, out)
        elif args.fps is None:
            (out / "fps").unlink()
        package = Path(tmp) / "install.tar"
        bundle(out, package)
        device(args.action, package)
    print("USB    http://192.168.3.1:8080/")
    print("Wi-Fi  http://192.168.4.1:8080/  (enable the AP in SYSTEM)")


if __name__ == "__main__":
    try:
        deploy_webrtc()
    except (OSError, subprocess.CalledProcessError, tarfile.TarError, ValueError) as error:
        sys.exit(str(error) if not isinstance(error, subprocess.CalledProcessError)
                 else f"{error.cmd[0]} failed (exit {error.returncode})")
