'use strict';

// Chrome and Safari can omit individual inbound-rtp counters. Never display a
// zero for a missing measurement, or mix samples across a change of SSRC.
function rates(old, now, submitted) {
  const s = old && old.id === now.id ? (now.timestamp - old.timestamp) / 1000 : 0;
  const delta = key => s > 0 ? now[key] - old[key] : NaN;
  const fixed = x => Number.isFinite(x) && x >= 0 ? x.toFixed(1) : '—';
  return {
    rx: fixed(delta('framesReceived') / s),
    decode: fixed(delta('framesDecoded') / s),
    present: fixed(submitted / s),
    rate: fixed(8e-6 * delta('bytesReceived') / s),
    buffer: fixed(1000 * delta('jitterBufferDelay') / delta('jitterBufferEmittedCount')),
    drops: now.framesDropped ?? '—'
  };
}

function viewer() {
  const el = id => document.getElementById(id);
  const video = document.querySelector('video');
  const status = (state, hint = '') => {
    el('state').textContent = state;
    el('hint').textContent = hint;
  };
  let active, retry;
  const link = location.hostname === '192.168.4.1' ? 'Wi-Fi AP' : 'USB';
  function release(url) {
    if (url) fetch(url, {method: 'DELETE', keepalive: true}).catch(() => {});
  }
  function stop() {
    clearTimeout(retry);
    const session = active;
    active = null;
    if (session) {
      clearInterval(session.timer);
      clearTimeout(session.timeout);
      if (session.frame != null) video.cancelVideoFrameCallback(session.frame);
      session.abort.abort();
      session.pc.close();
      release(session.url);
    }
    video.srcObject = null;
    for (const key of ['rx','decode','present','rate','buffer','drops']) el(key).textContent = '—';
    el('source').textContent = link + ' · WebRTC';
    el('toggle').textContent = '連線';
    status('已停止');
  }

  async function start() {
    stop();
    if (!window.RTCPeerConnection) return status('無法播放', '瀏覽器未提供 WebRTC');
    const pc = new RTCPeerConnection({iceServers: []});
    const session = {pc, abort: new AbortController()};
    active = session;
    el('toggle').textContent = '停止';
    status('連線中', '等待 VRX 與相機連線');
    const failed = message => {
      if (active !== session) return;
      stop();
      status('重新連線中', message);
      el('toggle').textContent = '停止';
      retry = setTimeout(start, 3000);
    };
    session.timeout = setTimeout(() => failed('未收到影像，請檢查 Air Unit 及 VRX 記錄'), 30000);
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'failed') failed('WebRTC 連線中斷');
    };
    let previous, frames, lastFrames, lastProgress = performance.now();
    pc.ontrack = ({track, receiver}) => {
      if (active !== session) return;
      video.srcObject = new MediaStream([track]);
      if ('jitterBufferTarget' in receiver) {
        try { receiver.jitterBufferTarget = 0; } catch { /* Browser policy */ }
      }
      if (video.requestVideoFrameCallback) {
        const frame = (_, meta) => {
          if (active !== session) return;
          frames = meta.presentedFrames;
          session.frame = video.requestVideoFrameCallback(frame);
        };
        session.frame = video.requestVideoFrameCallback(frame);
      }
      video.play().catch(() => {
        if (active === session) video.controls = true;
      });
      session.timer = setInterval(async () => {
        if (session.polling || active !== session) return;
        session.polling = true;
        try {
          const stats = await receiver.getStats();
          if (active !== session) return;
          for (const item of stats.values()) {
            if (item.type !== 'inbound-rtp' || item.kind === 'audio') continue;
            const values = rates(previous, item, frames - lastFrames);
            if (item.framesDecoded > (previous?.framesDecoded || 0)) lastProgress = performance.now();
            if (video.videoWidth && !video.paused) {
              clearTimeout(session.timeout);
              status('直播中');
              el('source').textContent = link + ' · WebRTC · ' + video.videoWidth + ' × ' + video.videoHeight;
            }
            for (const [key, value] of Object.entries(values)) el(key).textContent = value;
            previous = item;
            lastFrames = frames;
          }
          if (previous?.framesDecoded > 0 && performance.now() - lastProgress > 8000)
            failed('解碼停滯，請確認影像來源');
        } catch {
          failed('無法讀取接收統計');
        } finally {
          session.polling = false;
        }
      }, 1000);
    };
    try {
      const transceiver = pc.addTransceiver('video', {direction: 'recvonly'});
      const codecs = RTCRtpReceiver.getCapabilities?.('video')?.codecs || [];
      const hevc = codecs.filter(c => /^video\/H265$/i.test(c.mimeType));
      if (hevc.length && transceiver.setCodecPreferences) {
        transceiver.setCodecPreferences([...hevc, ...codecs.filter(c => /^video\/rtx$/i.test(c.mimeType))]);
      }
      const offer = await pc.createOffer();
      if (active !== session) return;
      if (!/^a=rtpmap:\d+ H265\/90000/im.test(offer.sdp)) {
        stop();
        return status('不支援 H.265', '瀏覽器未提供 WebRTC HEVC 接收能力，請試用新版 Chrome 或 Safari');
      }
      await pc.setLocalDescription(offer);
      // Send a single WHEP offer with all local candidates, no external STUN.
      if (pc.iceGatheringState !== 'complete') {
        await new Promise(resolve => {
          pc.onicegatheringstatechange = () => {
            if (pc.iceGatheringState === 'complete') resolve();
          };
          session.abort.signal.addEventListener('abort', resolve, {once:true});
        });
      }
      if (active !== session) return;
      const response = await fetch('/live/whep', {
        method: 'POST', headers: {'Content-Type':'application/sdp'},
        body: pc.localDescription.sdp, signal: session.abort.signal
      });
      if (response.status !== 201) throw Error('VRX 尚未提供影像 (HTTP ' + response.status + ')');
      const url = new URL(response.headers.get('Location'), location.href);
      if (url.origin !== location.origin || !url.pathname.startsWith('/live/whep/'))
        throw Error('WHEP 工作階段位址無效');
      if (active !== session) return release(url.pathname);
      session.url = url.pathname;
      await pc.setRemoteDescription({type:'answer', sdp:await response.text()});
    } catch (error) {
      failed(error.message);
    }
  }
  el('toggle').onclick = () => active || el('toggle').textContent === '停止' ? stop() : start();
  el('full').onclick = () => {
    if (document.fullscreenElement) document.exitFullscreen();
    else if (el('stage').requestFullscreen) el('stage').requestFullscreen();
    else video.webkitEnterFullscreen?.();
  };
  window.addEventListener('pagehide', stop);
  window.addEventListener('pageshow', event => { if (event.persisted) start(); });
  start();
}

if (typeof document !== 'undefined') viewer();
if (typeof module !== 'undefined') module.exports = {rates, viewer};
