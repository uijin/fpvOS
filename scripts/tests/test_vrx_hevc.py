"""Exercise the USB stream parser and local RTP forwarding without a VRX."""

from io import BytesIO
from pathlib import Path
import re
import runpy
import shutil
import socket
import subprocess
import tempfile
import unittest
from unittest.mock import Mock


script = runpy.run_path(str(Path(__file__).resolve().parents[1] / 'vrx-hevc.py'))
hevc_units = script['hevc_units']
PREFIX = b'\x00\x00\x00\x01'
IDR = b'\x26\x01\x80\x55'
PREDICTED = b'\x02\x01\x80\x55'


class VrxHevc(unittest.TestCase):
    def test_udp_receiver(self):
        receive = script['receive_hevc']
        state = bytearray()
        header = bytes([128, 96]) + bytes(10)
        self.assertEqual(receive(header + IDR, state), PREFIX + IDR)
        aggregate = b'\x60\x01\x00\x04' + IDR + b'\x00\x04' + PREDICTED
        self.assertEqual(receive(header + aggregate, state), PREFIX + IDR + PREFIX + PREDICTED)
        self.assertEqual(receive(header + aggregate[:-1], state), b'')
        first = header + b'\x62\x01\x93\x80'
        last = header + b'\x62\x01\x53\x55'
        self.assertEqual(receive(last, state), b'')
        self.assertEqual(receive(first, state), b'')
        self.assertEqual(receive(last, state), PREFIX + IDR)
        self.assertEqual(receive(first, state), b'')
        state.clear()  # A sequence gap invalidates the partial NAL.
        self.assertEqual(receive(last, state), b'')
        self.assertEqual(receive(header, state), b'')

    def test_udp_command(self):
        sender = script['udp_script']()
        subprocess.run(['sh', '-n'], input=sender, check=True)
        self.assertIn(b'rtp://$peer:$2', sender)
        self.assertIn(b'-c:v copy', sender)
        self.assertIn(b'SSH_CONNECTION', sender)

    @unittest.skipUnless(shutil.which('ffmpeg'), 'requires FFmpeg')
    def test_vrx_rtp_repeated_parameter_sets(self):
        # The diagnostic cache and the air stream can both deliver parameter
        # sets before the first keyframe. Stress FFmpeg's SDP conversion limit.
        if b'libx265' not in subprocess.check_output(['ffmpeg', '-hide_banner', '-encoders']):
            self.skipTest('requires libx265 to generate a short sample')
        sample = subprocess.check_output([
            'ffmpeg', '-loglevel', 'error', '-f', 'lavfi', '-i', 'testsrc2=s=160x120:r=60',
            '-frames:v', '4', '-c:v', 'libx265', '-x265-params', 'log-level=error:bframes=0',
            '-f', 'hevc', '-'], timeout=10)
        params = b''.join(PREFIX + nal for nal in re.split(b'\x00\x00\x00?\x01', sample)
                          if nal and nal[0] >> 1 in (32, 33, 34))
        self.assertTrue(params)
        sender = script['udp_script']().decode().split('fps=$1\n', 1)[1].split('\n{\n', 1)[0]
        # Ask the actual shell for its output arguments, then use a file
        # instead of a network socket so the regression runs offline.
        for tee, fps in [(True, 60), (True, 100), (False, 60)]:
            with self.subTest(tee=tee, fps=fps), tempfile.TemporaryDirectory() as tmp:
                probe = 'ffmpeg() { echo " E  tee muxer"; }' if tee else 'ffmpeg() { :; }'
                cmd = probe + '\npeer=127.0.0.1; fps=$1\n' + sender + '\nprintf "%s\\0" "$@"'
                raw = subprocess.check_output(['sh', '-eu', '-c', cmd, 'test', str(fps), '5600'],
                                              stderr=subprocess.PIPE)
                args = raw.decode().split('\0')[:-1]
                url = 'rtp://127.0.0.1:5600?pkt_size=1200'
                self.assertTrue(args[-1].endswith(url))
                if tee:
                    args[-1] = args[-1].replace(']' + url, ':pkt_size=1200]video.rtp')
                else:
                    args[-1:] = ['-pkt_size', '1200', 'video.rtp']
                output = subprocess.check_output([
                    'ffmpeg', '-v', 'error', '-f', 'hevc', '-framerate', str(fps),
                    '-i', 'pipe:0', *args], input=params * 20 + sample, cwd=tmp, timeout=10)
                self.assertNotIn(b'SDP:', output)
                data = (Path(tmp) / 'video.rtp').read_bytes()
                # Locate marker packets by payload type and the same SSRC.
                stamps = [int.from_bytes(m[1], 'big') for m in re.finditer(
                    rb'\x80\xe0..(....)' + re.escape(data[8:12]), data, re.DOTALL)]
                self.assertEqual(len(stamps), 4)
                self.assertEqual([(x - stamps[0]) % 2**32 for x in stamps],
                                 [i * 90000 // fps for i in range(4)])

    def test_buffered_playback(self):
        mux, player = script['buffered_commands'](60)
        self.assertEqual(mux[mux.index('-flush_packets') + 1], '0')
        self.assertEqual(mux[mux.index('-c:v') + 1], 'copy')
        self.assertIn('-noframedrop', player)
        self.assertNotIn('nobuffer', player)
        self.assertNotIn('low_delay', player)

    def test_frame_deadline(self):
        deadline = script['frame_deadline']
        frame = 1 / 60
        due = None
        # Pairs of frames arrive together. The output should stay evenly spaced.
        for i in range(120):
            arrival = (i - i % 2) * frame
            next_due = deadline(due, arrival, frame, .025)
            self.assertGreaterEqual(next_due, arrival)
            self.assertLessEqual(next_due, arrival + .025 + frame)
            if due is not None:
                self.assertAlmostEqual(next_due - due, frame, delta=.0004)
            due = next_due
        self.assertAlmostEqual(deadline(due, 5, frame, .025), 5.025)

    def test_camera_counters(self):
        data = bytearray()
        for i in range(301):
            header = bytearray(42)
            header[0] = 0x80
            header[9] = 60
            header[12:14] = ((65530 + i + (i >= 200)) % 65536).to_bytes(2, 'little')
            header[18:22] = ((2**32 - 50000 + i * 16667) % 2**32).to_bytes(4, 'little')
            header[1] = sum(header[2:]) % 256
            data.extend((PREFIX + header + PREFIX + IDR) * 2)
        with unittest.mock.patch('sys.stderr') as stderr:
            list(hevc_units(BytesIO(data), diagnostics=True))
            self.assertIn('1 counter gaps in 300 frames', stderr.write.call_args_list[0].args[0])
            self.assertIn('max 16.7 ms', stderr.write.call_args_list[0].args[0])

    def test_qgc_output(self):
        command = script['qgc_command'](60)
        self.assertEqual(command[-1], 'rtp://127.0.0.1:5600?pkt_size=1200')
        self.assertEqual(command[command.index('-c:v') + 1], 'copy')
        with self.assertRaises(ValueError):
            script['qgc_command'](0)

    @unittest.skipUnless(shutil.which('ffmpeg'), 'requires FFmpeg')
    def test_qgc_timestamps(self):
        encoders = subprocess.check_output(['ffmpeg', '-hide_banner', '-encoders'])
        if b'libx265' not in encoders:
            self.skipTest('requires libx265 to generate a short sample')
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as rx:
            try:
                rx.bind(('127.0.0.1', 0))
            except PermissionError:
                self.skipTest('local UDP sockets unavailable')
            rx.settimeout(2)
            sample = subprocess.check_output([
                'ffmpeg', '-loglevel', 'error', '-f', 'lavfi', '-i', 'testsrc2=s=160x120:r=60',
                '-frames:v', '4', '-c:v', 'libx265', '-x265-params', 'log-level=error:bframes=0',
                '-f', 'hevc', '-'], timeout=10)
            subprocess.run(script['qgc_command'](60, rx.getsockname()[1]), input=sample,
                           check=True, stdout=subprocess.DEVNULL, timeout=10)
            stamps = []
            while len(stamps) < 4:
                packet = rx.recv(4096)
                self.assertLessEqual(len(packet), 1200)
                self.assertEqual(packet[1] & 127, 96)
                if packet[1] & 128:  # Last packet of a picture.
                    stamps.append(int.from_bytes(packet[4:8], 'big'))
            self.assertEqual([(b - a) % 2**32 for a, b in zip(stamps, stamps[1:])], [1500] * 3)

    def test_split_headers(self):
        # False Annex B prefixes in the counter and in an extension.
        header = bytearray(48)
        header[0] = 0x80
        header[12:16] = PREFIX
        header[31] = 6
        header[1] = sum(header[2:42]) % 256
        header[42:] = PREFIX + b'\x02\x01'
        data = PREFIX + IDR + PREFIX + header + PREFIX[1:] + PREDICTED
        for split in range(1, len(data)):
            source = Mock()
            source.read1.side_effect = [data[:split], data[split:], b'']
            self.assertEqual(list(hevc_units(source)), [PREFIX + IDR, PREFIX + PREDICTED], split)

    def test_start_on_keyframe(self):
        params = [bytes([kind << 1, 1, 0x81]) for kind in (32, 33, 34)]
        units = params + [PREDICTED, b'\x26\x01\x40', IDR, PREDICTED]
        source = BytesIO(b'junk' + b''.join(PREFIX + unit for unit in units))
        self.assertEqual(list(hevc_units(source)),
                         [PREFIX + unit for unit in params + [IDR, PREDICTED]])

    def test_truncated_stream(self):
        for tail in (b'', b'\x80', b'\x80\x01', b'\x02', b'\x02\0'):
            self.assertEqual(list(hevc_units(BytesIO(PREFIX + IDR + PREFIX + tail))),
                             [PREFIX + IDR])


if __name__ == '__main__':
    unittest.main()
