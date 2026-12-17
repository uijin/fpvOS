const {test} = require('node:test');
const assert = require('node:assert/strict');
const {rates, viewer} = require('./viewer.js');

test('per-second rates use deltas, including jitter buffer', () => {
  const start = {id:1,timestamp:5000, framesReceived:30, framesDecoded:20, bytesReceived:900,
    jitterBufferDelay:4, jitterBufferEmittedCount:20};
  const end = {id:1,timestamp:7000, framesReceived:230, framesDecoded:216, bytesReceived:3000900,
    jitterBufferDelay:6, jitterBufferEmittedCount:220,framesDropped:4};
  assert.deepEqual(rates(start,end,190),{
    rx:'100.0',decode:'98.0',present:'95.0',rate:'12.0',buffer:'10.0',drops:4
  });
  assert.equal(rates(null,end,0).rx,'—');
  assert.equal(rates(start,{...end,id:2},0).decode,'—');
  assert.equal(rates(start,end,NaN).present,'—');
  assert.equal(rates(start,start,0).buffer,'—');
});
test('receive-only HEVC offer, answer and session deletion', async () => {
  const elements = {};
  const calls = [];
  const listeners = {};
  const url = '/live/whep/03420eb2-8dd1-4fa7-88a3-5590487b11ef';
  global.location = new URL('http://192.168.4.1:8080/');
  global.document = {getElementById:id=>elements[id]??={},querySelector:()=>({})};
  global.RTCRtpReceiver = {getCapabilities:()=>({codecs:[{mimeType:'video/H265'},{mimeType:'video/VP9'}]})};
  let answer, selected, closed = false, h265 = true;
  global.RTCPeerConnection = class {
    iceGatheringState='complete';
    addTransceiver(kind, opts) {
      assert.equal(kind,'video');
      assert.equal(opts.direction,'recvonly');
      return {setCodecPreferences:choices=>selected=choices};
    }
    async createOffer(){return {sdp:h265?'a=rtpmap:49 H265/90000':'a=rtpmap:98 VP9/90000'};}
    async setLocalDescription(offer){this.localDescription=offer;}
    async setRemoteDescription(desc){answer=desc;}
    close(){closed=true;}
  };
  global.window = {RTCPeerConnection,addEventListener:(event,cb)=>listeners[event]=cb};
  global.fetch = async (path,opts)=>{
    calls.push([path,opts.method]);
    return {status:201,headers:new Headers({Location:url}),text:async()=>'answer'};
  };
  viewer();
  await new Promise(r=>setImmediate(r));
  assert.deepEqual(selected,[{mimeType:'video/H265'}]);
  assert.deepEqual(answer,{type:'answer',sdp:'answer'});
  listeners.pagehide();
  assert.ok(closed);
  assert.deepEqual(calls,[['/live/whep','POST'],[url,'DELETE']]);
  h265=false;
  await elements.toggle.onclick();
  assert.equal(elements.state.textContent,'不支援 H.265');
  assert.equal(calls.length,2);
});
