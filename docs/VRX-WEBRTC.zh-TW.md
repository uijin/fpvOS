# 在 Ascent VRX Pro 上執行 WebRTC 播放器

此版本讓 VRX 提供網頁及 H.265 WebRTC 串流。完成安裝後，Mac 或手機只需瀏覽器，播放期間不需要 SSH、Mac 橋接程式或網際網路。接收端需要支援 WebRTC H.265。第一版傳送相機原始影像，沒有 VRX HUD、Betaflight OSD、音訊或遙測。

**驗證狀態**　舊版曾在 VRX 上播放，切換至 720p60 後遇到 FFmpeg 寫入 RTSP 標頭失敗。新版改用 VRX 本機 RTP。已在 Mac 交叉編譯 Linux ARM64 工具，測試重複參數集下的 RTP 封裝、時間戳、按需擷取、網頁路由、模擬 WHEP 協商及更新回復。新版的 USB／Wi-Fi 播放、實際顯示幀率及延遲仍待實機驗證。

## 從舊版更新

關閉所有 WebRTC 分頁，在執行 `vrx-hevc.py` 的終端機按 Ctrl+C 停止 QGC 轉送。相機已設為 720p60 時，在專案根目錄執行以下指令。

```sh
python3 scripts/vrx-webrtc/deploy.py update --fps 60
```

更新會驗證並沿用已安裝的 MediaMTX，替換播放器、擷取工具與設定，再重新啟動服務。若新版啟動檢查失敗，會還原舊版。省略 `--fps` 會保留 VRX 上的 fps 設定。此參數只控制時間戳，不會切換 Air Unit 解析度或幀率。

## 第一次安裝

1. 用 USB 資料線接上從 microSD 啟動的 VRX Pro。Air Unit 可以先關機。確認 Mac 已有 Python 3.9 以上、Go 1.20 以上及 OpenSSH，並已核對 VRX 主機金鑰。SSH 設定見[重刷後清單](VRX-POST-FLASH.zh-TW.md)。
2. 關閉其他使用診斷擷取的工作，包括先前為 QGC 或 SDL2 啟動的 `vrx-hevc.py`。安裝程式會檢查 ARM64 環境、診斷擷取、FFmpeg 的 tee 和 RTP 輸出、本機 UDP 狀態與可用空間。
3. 從專案根目錄執行以下指令。相機為 720p100 時使用 `100`，1080p60 或 720p60 使用 `60`。這只設定封裝時間戳，請先在 VRX 選單確認實際影格率。

```sh
python3 scripts/vrx-webrtc/deploy.py install --fps 100
```

安裝程式透過 USB SSH 操作 `root@192.168.3.1`。Mac 下載 [MediaMTX v1.22.1](https://github.com/bluenviron/mediamtx/releases/tag/v1.22.1) 的 Linux ARM64 發行檔並比對固定 SHA-256。若 Mac 無法連網，可事先取得同一發行檔，安裝時加上 `--archive /path/to/mediamtx_v1.22.1_linux_arm64.tar.gz`。VRX 不需要下載套件。

安裝位置為 `/opt/fpvos-webrtc` 與 `/etc/init.d/S85fpvos-webrtc`，重新開機會啟動。既有路徑會讓安裝中止，避免覆寫檔案。首次啟動檢查程序與 TCP 8080、8889，若失敗就回復。此檢查不會打開相機串流。重刷整張卡後需要重新安裝。

## 收看

讓 Air Unit 持續有風扇散熱再上電。確認影像鏈路已建立，先用一個前景分頁測試。

| 連線方式 | 操作 | 安裝成功後開啟 |
|---|---|---|
| USB CDC-NCM | 用資料線接上 VRX | [USB 播放器](http://192.168.3.1:8080/) |
| fpvOS Wi-Fi AP | 接好 Wi-Fi 天線，在 SYSTEM 開啟 WiFi AP，連到該 AP | [Wi-Fi 播放器](http://192.168.4.1:8080/) |

Wi-Fi AP 依舊每次開機預設關閉。既有 Spectator View 繼續使用原本的 80 埠。新頁面開放給相應 USB 或 Wi-Fi 子網的裝置，沒有額外登入。請只在可信任的本機網路使用，並更換 AP 預設密碼。網頁與協商使用 HTTP，媒體由 WebRTC 加密。請勿把這些埠轉送到網際網路。

頁面會自動連線，支援停止、重連及全螢幕。最後一位觀眾離開後，MediaMTX 會在約 3 秒後停止擷取。網路突然中斷時還要等 WebRTC 判斷連線失效。要切回 QGC 時先停止所有網頁播放，待釋放擷取鎖後使用[原有 UDP 5600 指令](VRX-HEVC.md#direct-udp-from-the-vrx)。

## 影像路徑

```text
kestrel-gnd 診斷擷取（tmpfs） → strip 過濾 AR8030 標頭
  → FFmpeg -c:v copy → RTP/H.265 UDP 127.0.0.1:5602
  → MediaMTX → WebRTC 媒體 UDP 8189 → 瀏覽器 <video>
```

[Go 網頁服務](../scripts/vrx-webrtc/viewer.go)從 TCP 8080 提供內嵌網頁，將同來源的 WHEP 請求轉給 VRX 本機的 `127.0.0.1:8889`。瀏覽器只協商接收 H.265。無需外部 STUN、TURN 或 CDN。[MediaMTX 設定](../scripts/vrx-webrtc/mediamtx.yml)指定 USB 與 Wi-Fi 的 ICE 位址，最多允許四位觀眾，共用一個按需啟動的發送程序。每位觀眾各佔一份傳輸頻寬。

MediaMTX 按需開啟[本機 RTP 來源](https://mediamtx.org/docs/publish/rtp)。播放器每 500 毫秒檢查 `/proc/net/udp` 及 MediaMTX 的檔案描述符，確認該程序正在接收 5602 才啟動擷取。FFmpeg 透過 tee 送出 RTP，MediaMTX 設定檔提供固定的 `H265/90000` 對應。這樣可略過舊版 FFmpeg 建立 RTSP 標頭的步驟，保留碼流內的 VPS、SPS 和 PPS。

此版本仍使用[既有診斷擷取路徑](VRX-HEVC-ARCHITECTURE.zh-TW.md)。啟動擷取時，若 HDMI 沒有接螢幕，原有腳本會在本次開機期間強制啟用 HDMI。安裝程式不改動 `kestrel-gnd`、相機設定、Wi-Fi 防火牆或 5600 埠。

## 判讀數據

- 接收及解碼 fps 採用 WebRTC 的 `framesReceived` 與 `framesDecoded` 每秒增量。
- 提交合成 fps 來自 `requestVideoFrameCallback` 的 `presentedFrames` 增量。此數值無法證明螢幕實際更新了相同張數。缺少統計時顯示「—」。
- 緩衝 ms 為取樣期間 `jitterBufferDelay` 增量除以 `jitterBufferEmittedCount` 增量，再轉成毫秒。端到端延遲需另用高速攝影機量測。
- 比較 USB 和 Wi-Fi 時固定相機模式、同一個前景瀏覽器視窗和螢幕更新率。若接收接近 100 fps、解碼也接近 100 fps，只有提交合成較低，優先檢查瀏覽器合成和螢幕更新率。Wi-Fi 收不到完整碼流時，先以 USB 比對。原始 H.265 的碼率可能高於既有網頁預覽的 5 Mbps。

## 維護與排查

從專案根目錄透過 USB 操作，每次選擇一項。

| 指令 | 用途 |
|---|---|
| `python3 scripts/vrx-webrtc/deploy.py check` | 安裝前檢查，不寫入 VRX |
| `python3 scripts/vrx-webrtc/deploy.py status` | 顯示程序、埠檢查及最近 20 行日誌 |
| `python3 scripts/vrx-webrtc/deploy.py stop` | 停止服務至下次開機或手動啟動 |
| `python3 scripts/vrx-webrtc/deploy.py start` | 啟動已安裝的服務 |
| `python3 scripts/vrx-webrtc/deploy.py restart` | 重新啟動服務 |
| `python3 scripts/vrx-webrtc/deploy.py remove` | 停止並移除專用安裝目錄及啟動腳本 |

若提示不支援 H.265，請換支援 WebRTC HEVC 接收的瀏覽器及硬體。若頁面反覆重連，先查 `status` 和 `/tmp/fpvos-webrtc.log`，確認 Air Unit 正在傳送、沒有其他擷取工作，且瀏覽器能接收 UDP 8189。首次加入串流可能需要等待下一張關鍵畫面。
