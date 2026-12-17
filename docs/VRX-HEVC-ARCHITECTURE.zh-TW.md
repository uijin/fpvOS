# Ascent VRX Pro 的 H.265 串流架構

**目前已能由 VRX 直接將 H.265 以 RTP/UDP 送到 Mac 的 QGroundControl（UDP 5600）。** 視訊走 USB CDC-NCM 網路，SSH 負責部署、啟停與維持工作階段。VRX 上的 FFmpeg 只封裝原始碼流，不重新編碼，也不疊加 VRX 的 HUD 或選單。

目前仍靠診斷擷取檔與外部程式轉送。下圖說明預設的 FFmpeg 路徑。另有[原生 Go 整幀與逐片轉送實驗](VRX-SLICE.zh-TW.md)，可在相同擷取條件下比較兩種封裝時機。將 RTP 轉送整合進 `kestrel-gnd` 仍是提案。

相關文件包括[啟動與播放指南](VRX-HEVC.md)及[重刷 fpvOS 後的操作清單](VRX-POST-FLASH.zh-TW.md)。

## 1. 現行架構與封包路徑

以下以原廠韌體的 Ascent Lite+、執行 fpvOS `2026.11.beta1` 的 VRX Pro 及 MacBook 為例。圖中實線代表影像資料，虛線代表控制連線。

```mermaid
flowchart TD
    AU["Ascent Lite+ · H.265 · 720p100"] -->|RF| RF
    subgraph VRX["Ascent VRX Pro · fpvOS"]
        RF["AR8030 讀取影像資料"] --> RE["NAL 解析與畫面重組"]
        RE --> DEC["解碼與 HUD 合成"]
        DEC --> HDMI["HDMI 顯示"]
        DEC --> WEB["Spectator View · H.264"]
        RE --> DVR["DvrSink · 原始碼流錄影"]
        RF --> CAP["診斷擷取 · /tmp/vdump.bin"]
        CAP --> GO["Go 過濾 AR8030 標頭"]
        GO --> FF["FFmpeg · H.265 RTP 封裝"]
    end
    subgraph MAC["MacBook"]
        CTRL["vrx-hevc.py · 啟停控制"]
        QGC["QGroundControl"]
        LIVE["SDL2 播放或解碼檢查"]
    end
    CTRL -.->|SSH| CAP
    FF -->|UDP 5600| QGC
    FF -->|UDP 5601| LIVE
```

圖中的兩個 UDP 目的埠是替代選項。每次只啟動一個擷取工作。要讓 QGC 接收已設為 720p100 的相機影像，在專案根目錄執行下列指令，並保持終端機開啟。

```sh
python3 scripts/vrx-hevc.py --udp --qgc --fps 100
```

QGC 選擇 **UDP h.265 Video Stream**，監聽 `0.0.0.0:5600`。`--fps 100` 控制封裝時的時間戳，相機模式需另行設定。省略 `--udp` 會切換到早期 SSH 方案，影像經 SSH 傳到 Mac，再由 Mac 上的 FFmpeg 封裝並送到 `127.0.0.1:5600`。

### 影像從哪裡取出

早期示意圖把擷取點稱為「Raw DVR」。實際上，`kestrel-gnd` 在呼叫 `consume()` **之前**就將 AR8030 讀到的資料寫入診斷檔。此時尚未完成 NAL 解析和畫面重組，轉送也不必開啟 DVR 錄影。

1. [Mac 啟動程式](../scripts/vrx-hevc.py)交叉編譯 Linux ARM64 版的 Go 工具，透過 SSH 暫時部署到 VRX。程式由 SSH 連線取得 Mac 的 USB 位址，實測為 `192.168.3.200`。
2. [擷取腳本](../scripts/vrx-hevc.sh)以 `/tmp/vdump.req` 請求擷取，讀取 `/tmp/vdump.ps` 的 VPS、SPS、PPS 及 `/tmp/vdump.bin` 的影像。檔案位於 tmpfs，腳本約每 5 ms 輪詢一次，每 2–3 秒輪替一次，避免達到單檔約 64 MiB 的上限。
3. [Go 過濾程式](../scripts/vrx-strip.go)移除 AR8030 附加資料，避免將標頭中的位元組誤認為 H.265 起始碼，並等待可開始解碼的畫面。
4. [VRX 端發送腳本](../scripts/vrx-udp.sh)以 FFmpeg `-c:v copy` 封裝 RTP，使用 payload type 96 與 `pkt_size=1200`。視訊直接送往 Mac，沒有 SSH 加密。結束控制連線後，發送程序也會停止。

## 2. 四種方案比較

| 項目 | Spectator View | 早期 SSH 方案 | 現行 VRX 直送 UDP | 原生 RTP 轉送提案 |
|---|---|---|---|---|
| 狀態 | fpvOS 內建 | 已實作 | 已實作 | 尚未實作 |
| 影像來源 | VRX 顯示畫面 | 診斷擷取 | 診斷擷取 | VideoOut 重組後的畫面 |
| 編碼 | 重新編碼為 H.264 | 保留 H.265 | 保留 H.265 | 保留 H.265 |
| 影格率 | 預設上限 30 fps | 隨來源 | 已驗證 720p100 解碼 | 目標為保留來源影格率 |
| VRX HUD／選單 | 有 | 無 | 無 | 無 |
| VRX 到 Mac | HTTP/TCP | SSH/TCP | RTP/UDP | RTP/UDP |
| 轉送用暫存檔 | 無 | tmpfs | tmpfs | 預計無 |
| 外部 FFmpeg 封裝 | 無 | QGC 模式在 Mac 執行 | 在 VRX 執行 | 預計無 |
| 顯示初始化 | 需要螢幕來源 | 腳本可強制啟用 HDMI | 腳本可強制啟用 HDMI | 需另驗證無螢幕啟動 |
| 重編 `kestrel-gnd` | 無需 | 無需 | 無需，另編譯 Go 工具 | 需要 |
| 端到端延遲 | 先前體感約 1 秒 | 未量測 | 體感低，未量測 | 50–100 ms 為目標 |

Spectator View 的預設值見[使用指南](GUIDE.md#the-wifi-spectator-view)與上游的 [`web_fps` 設定](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/dvr/settings.hpp#L29)。原生轉送仍需要 RAM 保存畫面、佇列與封包。可省去的是診斷檔的寫入、輪詢和輪替。

## 3. 實機測試與限制

下表為 720p100 測試紀錄。相機速率由影像標頭的時間戳推算。解碼與呈現數據來自 **UDP 5601 的 [SDL2 播放器](../scripts/vrx-live.c)**，連續觀察約 50 秒。

| 觀測項目 | 結果 | 解讀 |
|---|---|---|
| 相機輸出 | 約 100.13 fps | 相鄰畫面時間戳差的中位數約 9,987 µs |
| Mac 解碼 | 約 100 fps | 解碼可跟上該次來源速率 |
| SDL2 提交顯示 | 約 83–86 fps | 短時間內收到多張畫面時，播放器會略過較舊畫面的顯示以降低延遲 |
| RTP 序號缺口 | 0 | 該次觀察期間未偵測到序號缺口 |
| 解碼錯誤 | 0 | 該次觀察期間未回報解碼錯誤 |

另一次測試已確認 QGC 的 UDP 5600 通訊端收到 VRX 送來的資料。**尚未量測 QGC 實際顯示的 fps，也未量測相機到螢幕的端到端延遲。** 即使每秒解碼 100 張，播放緩衝、呈現策略和螢幕更新率仍會影響流暢度。

若要比較方案，可固定相機模式、接收端和螢幕更新率，讓相機拍攝毫秒計時器，再用另一台高速攝影機同時拍下計時器與 Mac 預覽。逐格比較兩者讀值，記錄多次樣本的中位數和第 95 百分位數。長時間桌面測試時，請持續為 Air Unit 送風散熱。

## 4. 原生 RTP Forwarder 設計提案

以下為完整畫面的整合方案。若要在第一片抵達時就轉送，需在 `VideoOut::nal()` 驗證切片後分流。`on_picture()` 只在畫面重組結束時收到通知。

建議新增 `RtpForwardSink`，實作現有的 `bus::VideoSink` 介面。讓它與 `DvrSink` 並列接收壓縮影像，省去診斷擷取、外部 Go 過濾程式及 FFmpeg 封裝程序。

```mermaid
flowchart TD
    AU["Air Unit · H.265"] -->|RF| AR["AR8030"]
    AR --> VO["VideoOut · NAL 解析與畫面重組"]
    VO --> DEC["解碼與 HUD"]
    DEC --> DISP["HDMI / Spectator View"]
    VO --> DVR["DvrSink"]
    DVR --> SD["SD 卡"]
    VO --> SINK["RtpForwardSink · 提案"]
    SINK --> Q["有容量上限的佇列"]
    Q --> RTP["獨立執行緒 · HEVC RTP 封裝與傳送"]
    RTP -->|USB 網路 · UDP 5600| MAC["MacBook · QGroundControl"]
```

### 上游程式碼與整合位置

實機使用 `kestrel-gnd` [`73df162`](https://github.com/gehee/kestrel-gnd/tree/73df1622f8c342943a08a982b2f457bd351aca3a)。本次查核時，fpvOS 的 [Buildroot 套件設定](../br-external/package/kestrel/kestrel.mk)指定 [`ac54934`](https://github.com/gehee/kestrel-gnd/tree/ac54934bac5ea3672abe26937befccba747a8ee1)。兩版皆在 `app/wiring.cpp` 註冊 DVR。下表連結固定指向實機版本。

| 上游檔案 | 現有職責與提案的關係 |
|---|---|
| [`radio/ar8030_link.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/radio/ar8030_link.cpp#L515-L564) | 讀取 RF 影像資料，現行診斷擷取在此分流。 |
| [`radio/video_out.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/radio/video_out.cpp#L783-L875) | 處理 NAL、重組畫面，透過 `on_picture()` 分送給各 Sink。 |
| [`base/bus.hpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/base/bus.hpp#L285-L304) | 定義 `bus::VideoSink` 介面、參數集通知與關鍵畫面請求。 |
| [`radio/ar8030_link.hpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/radio/ar8030_link.hpp#L70) 與 [`radio/video_out.hpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/radio/video_out.hpp#L87-L96) | `add_video_sink()` 轉呼叫 `VideoOut::add_sink()`。 |
| [`dvr/dvr_sink.hpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/dvr/dvr_sink.hpp) 與 [`dvr/dvr_sink.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/dvr/dvr_sink.cpp) | 參考現有非同步佇列、畫面生命週期及關鍵畫面處理。 |
| [`dvr/dvr.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/dvr/dvr.cpp#L1141-L1166) | 管理 DVR 與網頁預覽的螢幕編碼器。 |
| [`app/main.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/app/main.cpp#L110-L131) | 先初始化顯示，再啟動無線接收。需另外檢查無螢幕啟動流程。 |
| [`app/wiring.cpp`](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/app/wiring.cpp#L10-L29) | **建議整合點**。在 `run_radio()` 內與 `DvrSink` 一起註冊，放在 `link->run()` 之前。 |

### 執行緒與封包處理

- **保護 RF 接收執行緒**。在 `on_picture()` 只保留畫面參照或必要的副本，交給有容量上限的佇列。獨立執行緒負責封裝與傳送。佇列滿時記錄丟棄數，避免阻塞接收或持續累積延遲。
- **讓接收端能開始與恢復解碼**。以 `on_parameter_sets()` 保存 VPS、SPS、PPS，在開始或重新同步時搭配可隨機存取的畫面送出。需要時透過 `take_keyframe_request()` 請求關鍵畫面。轉送期間應透過 `needs_stream()` 要求完整畫面，避免直接串接多路獨立條帶碼流。
- **依 [RFC 7798](https://www.rfc-editor.org/rfc/rfc7798.html#section-4) 封裝 HEVC**。使用 90 kHz RTP 時鐘。固定 100 fps 時，每張畫面的時間戳增加 900。同一畫面的封包共用時間戳，最後一包設定 marker bit。超過封包大小限制的 NAL 使用 FU 分片。

### YAML 設定草案

> **以下鍵值尚未實作，寫入現行 `kestrel-gnd.yaml` 不會啟用轉送。** 目前請使用第 1 節的啟動指令。

```yaml
video_forward: true
video_forward_host: 192.168.3.200
video_forward_port: 5600
video_forward_protocol: rtp
video_forward_mtu: 1400
```

上例保留最初草案的 `1400`。網路介面的 MTU 與 RTP 封包大小是不同的限制。實作前應明確定義設定值是否包含 IP、UDP 與 RTP 標頭。初次驗證建議沿用現有 FFmpeg 的 `pkt_size=1200` 作比較。靜態目的位址也需符合 Mac 當次取得的 USB 位址。

### 尚待驗證

原生轉送的預期效益是減少輪詢和跨程序處理造成的延遲波動，並讓 VRX 能自行啟動轉送。開機自動轉送、免 SSH、免 HDMI 初始化都需要另外整合與測試。應在相同條件下比對現行方案與原生方案的端到端延遲、顯示影格間隔、丟幀數及 CPU 使用量，並確認接收端停止讀取時，HDMI 與 DVR 仍能正常運作。
