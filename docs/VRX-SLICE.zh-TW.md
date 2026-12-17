# Ascent VRX Pro 的 H.265 逐片轉送與幀率控制實驗

這組實驗比較提早送出分片和調整整幀發送間隔對 QGroundControl 流暢度的影響。用 720p60 飛行錄影重播時，固定幀率的 `--fixed` 看起來最流暢。限制等待時間的 `--paced` 以 30 ms 的觀感優於 20 和 35 ms，因此[實機測試](#實機即時轉送)也從 30 ms 開始。只指定 `--udp` 時仍使用原有 FFmpeg 方案。

所有指令都從 fpvOS 專案根目錄執行。需要 Python 3.9 以上和 Go 1.20 以上。實機連線需要 OpenSSH，離線解碼檢查需要 Mac 上的 FFmpeg。

## 關機時用 Mac 重播

如果工作目錄已有本次產生的 10 秒測試樣本，可直接執行以下指令。檔案放在 Git 忽略的 `out/` 內。新 checkout 可改用下節的實機取樣檔。

```sh
sample=out/vrx-synthetic-720p60.fpv
python3 scripts/vrx-hevc.py --replay "$sample" --probe
python3 scripts/vrx-hevc.py --replay "$sample" --native --check --fps 60
python3 scripts/vrx-hevc.py --replay "$sample" --slice --check --fps 60
```

`--check` 在 Mac 上逐包重組 RTP，將有結尾標記的畫面交給 FFmpeg 解碼，不需要網路。檢查會比對解碼實際輸出幀數與標記數。若 FFmpeg 記錄錯誤、兩個數字不符或中途出現未結束的畫面，檢查失敗。定時取樣結尾截斷的最後一幀會另外提示並略過。

若要直接在 QGC 看重播，先讓 QGC 監聽 **UDP h.265 Video Stream** 的 `0.0.0.0:5600`，再執行下列其中一行。重播只使用 Mac 的 `127.0.0.1:5600`，不需要 SSH、VRX 或 Air Unit。

若第一幀尚未送完就收到 `connection refused`，四種 QGC 重播模式都會在啟動後 10 秒內自動重試。每次等 0.5 秒後重新讀檔，從完整關鍵幀開始，重設 RTP 與統計。送出第一個完整畫面之後，遇到錯誤會停止，避免突然跳回片頭。若持續失敗，在 Mac 執行 `lsof -nP -iUDP:5600`，確認 QGroundControl 正在監聽 IPv4 的 `*:5600` 或 `127.0.0.1:5600`。若沒有，請重新選取上面的視訊來源和位址後再試。

```sh
python3 scripts/vrx-hevc.py --replay "$sample" --native --qgc --fps 60
python3 scripts/vrx-hevc.py --replay "$sample" --slice --qgc --fps 60
python3 scripts/vrx-hevc.py --replay "$sample" --fixed --qgc --fps 60
```

合成樣本以 x265 產生 720p60 測試圖，每張畫面有兩片，刻意把到達時間錯開約 8.33 ms。這項間隔是模擬輸入，不能當成實機延遲改善。

### 固定幀率對照組

| 重播模式 | 發送方式 | 比較目標 |
|---|---|---|
| `--native` | 依錄製時的讀取節奏，收齊整幀再送 | 原始節奏的基準 |
| `--slice` | 同樣依錄製節奏，盡早發送已收齊的分片 | 提早發送部分資料能否改善流暢度 |
| `--fixed` | 同 Native 組裝整幀，依 `--fps` 排定每幀第一包的時間 | 降低發送間隔抖動能否改善流暢度 |
| `--paced` | 整幀到齊後，依目標幀率與等待上限排程 | 估算即時播放的流暢度與等待時間 |

`--fixed` 只支援離線重播，預設 60 fps，每幀相隔約 16.67 ms。解析及同步仍採用檔案中的時間戳。第一個可解碼畫面立即送出，同一幀的封包連續送出。以第一幀為基準計算後續時間，若排程遲到半幀或以上，重新計時以免連續補送。保留可解碼的畫面順序，不補幀、不重新編碼。錄影中的缺口可能因此縮短。此模式能預讀資料，無法據此推算即時傳輸需要的緩衝或延遲。

QGC 重播結束時，`Replay output` 列出相鄰幀最後一包（RTP Marker）寫出時間差的平均值、百分位數、最大值、超過 30 ms 的次數和重新計時次數。`VRX pipe` 顯示錄製當時的讀取統計，四組都會保留原始間隔。QGC 的解碼、緩衝及螢幕呈現時間需另行量測。

沒有 QGC 時可用 `--fixed --check` 依指定幀率送進本機解碼管線，同樣會列出輸出間隔。兩分鐘的樣本約需兩分鐘。Native 和 Slice 的 `--check` 仍採快速解碼。

### 有等待上限的重播

使用 `--paced` 在 Mac 上重播同一段飛行錄影。先讓 QGC 監聽 UDP 5600。比較時只改變 `--buffer-ms`，並保留相同的播放設定。

```sh
sample=out/vrx-flight-720p60.fpv
python3 scripts/vrx-hevc.py --replay "$sample" --paced --buffer-ms 30 --qgc --fps 60
```

將 `--qgc` 換成 `--check` 可依相同節奏送進本機 FFmpeg 解碼管線。`--replay` 和 `--udp` 下只有 `--paced` 接受 `--buffer-ms`，範圍 0–45 ms，預設 30 ms。0 表示到齊就送。原有 SSH 即時轉送至 QGC 的 `--buffer-ms` 仍預設為 25 ms。

以錄影中確認整幀到齊的讀取時間為最早發送時間。第一幀到齊就送。後續每幀先依前一幀的預定時間加上一個週期（60 fps 約 16.67 ms），再將結果限制在「本幀到齊時間」至「本幀到齊時間加等待上限」之間。即使多幀在同一次讀取到齊，也會逐幀排程。若相機幀晚到，就從晚到的時間重新計算下一幀。整個過程保留原有畫面與 RTP 封裝。

看終端機最後兩行統計時，請區分以下數值。

- `Replay buffer` 的 `planned_mean_ms` 和 `planned_max_ms` 是演算法安排的等待時間。`actual_wait_ms` 是從錄影中的到齊時刻映射到重播時鐘後，到準備寫出第一包為止的實際時間差。系統排程或前幀寫出阻塞都可能使它超過上限。
- `Replay output` 的 `over_30ms` 是相鄰兩幀末包寫出間隔超過 30 ms 的次數。這個門檻固定為 30 ms，與 `--buffer-ms` 無關。這些數值無法直接代表 QGC 的掉幀數或端到端延遲。

同一份 7,191 幀飛行錄影，以模擬時鐘跑過 0–45 ms 的每個整數上限，以下列出部分結果。模擬排除了主機排程、網路和解碼負載。

| 等待上限 | 平均等待 | 超過 30 ms 的間隔數 | 最長間隔 |
|---:|---:|---:|---:|
| 0 ms | 0.0 ms | 253 | 65.47 ms |
| 20 ms | 13.9 ms | 69 | 51.27 ms |
| 25 ms | 18.2 ms | 43 | 46.27 ms |
| 30 ms | 22.6 ms | 17 | 41.27 ms |
| 35 ms | 27.1 ms | 6 | 36.27 ms |
| 42 ms | 33.5 ms | 0 | 29.27 ms |

一次 30 ms 的全長 `--check` 測試中，預定等待最長 30.00 ms，實際平均等待 22.79 ms、最長 45.74 ms。7,190 個輸出間隔中有 20 個超過 30 ms。實際結果會隨 Mac 負載變化。

## Phase 0　統計與取樣

VRX 用 USB 接上 Mac。確認 Air Unit 已連線、維持散熱且相機模式為 720p60。關閉 WebRTC 播放分頁，停止其他診斷擷取。每次只開一個工作。

```sh
mkdir -p out
sample="out/vrx-$(date +%Y%m%d-%H%M%S).fpv"
python3 scripts/vrx-hevc.py --probe --seconds 10 --record "$sample"
```

僅需統計時可省略 `--record "$sample"`。計時從第一批資料開始，預設 10 秒，可指定 1–120 秒。1–10 秒的短錄影先暫存在 VRX 記憶體，達到 32 MiB 上限會提前停止，結束後才透過 SSH 傳到 Mac。樣本包含原始影像與相機標頭，請勿公開含有私人畫面的檔案。

### 兩分鐘動態取樣

讓 VRX 全程經由 USB 連接 Mac。以上次桌面樣本約 10.4 Mbps 估算，120 秒約需 155 MB，實際大小視碼率而定。請先確認 Mac 的可用空間。取樣會獨占診斷擷取，這段時間沒有 QGC 即時轉送。可以先在地面移動相機，拍攝有明顯線條和紋理的場景。

```sh
mkdir -p out
sample="out/vrx-motion-$(date +%Y%m%d-%H%M%S).fpv"
python3 scripts/vrx-hevc.py --probe --seconds 120 --record "$sample"
```

11–120 秒的錄影由 VRX 在每次讀取時記下時間，另一個 goroutine 透過 USB 上的 SSH 分批寫入 Mac 的暫存檔。這保留了 VRX 的讀取邊界，SSH 的 CPU 負載仍可能影響取樣。佇列最多容納 16 批，約 5 MiB。傳輸速度持續不足時會回報 `recording queue full` 並結束。傳輸失敗或按 Ctrl+C 中斷會捨棄暫存檔。

等到 `Saved timestamped VRX sample` 出現，再確認顯示的資料時間接近 120 秒。腳本會檢查檔案結構和結尾標記，且不會覆寫同名檔。取樣完成後即可關閉設備。在同一個終端機用同一份樣本重播，先讓 QGC 監聽 UDP 5600，再依序執行以下指令。

```sh
python3 scripts/vrx-hevc.py --replay "$sample" --native --qgc --fps 60
python3 scripts/vrx-hevc.py --replay "$sample" --fixed --qgc --fps 60
python3 scripts/vrx-hevc.py --replay "$sample" --slice --qgc --fps 60
```

比較相同場景的移動畫面，例如垂直邊緣平移時是否有短暫停頓。保持 QGC 設定與螢幕更新率一致。一般 MP4 錄影缺少分片讀取時間，無法用於這組比較。若需核對可解碼幀數，將各行的 `--qgc` 改為 `--check`。

本機以 720p60 合成資料即時模擬 120 秒取樣，檔案為 155 MB，整幀與逐片重播皆解出 7,200 幀。實機兩分鐘飛行樣本為 131.64 MB，首末讀取時間相差 119.994 秒。略過啟動積壓、等待同步的區段和不完整尾幀後，Native、Slice、Fixed 和 Paced（30 ms）都解出 7,191 幀（第 251–7,441 幀），逐幀雜湊相同。

若本機有這份樣本，可用下列指令比較同一段畫面的發送節奏。建議觀察第 96 秒附近的兩個 IDR，以及第 100–104 秒變化較大的畫面。原始讀取時間與固定幀率重播的起點略有不同，請以場景對齊。

```sh
python3 scripts/vrx-hevc.py --replay out/vrx-flight-720p60.fpv --native --qgc --fps 60
python3 scripts/vrx-hevc.py --replay out/vrx-flight-720p60.fpv --paced --buffer-ms 30 --qgc --fps 60
python3 scripts/vrx-hevc.py --replay out/vrx-flight-720p60.fpv --fixed --qgc --fps 60
```

### 統計欄位

| 統計欄位 | 判讀方式 |
|---|---|
| `frames`、`slices`、`numbered` | 觀察到結尾的畫面數、其中的 VCL NAL 數和帶有編號旗標的片數。包含等待關鍵畫面期間的資料。 |
| `multi`、`same-read` | 多片畫面數與第一、最後一片在同一次讀取完成的比例。比例愈高，可提早轉送的機會通常愈少。 |
| `span_ms` | 每幀首片到末片完成解析時對應的讀取時間差，列出 p50、p90、p95 和最大值。單片畫面為 0。 |
| `camera_ms_p50` | 由相鄰相機畫面標頭推得的拍攝間隔中位數。60 fps 約 16.67 ms，100 fps 約 10 ms。 |
| `gaps`、`bad`、`dropped` | 相機序號不連續次數、偵測到的異常標頭或分片、放棄組合的畫面。這些值不能代表 USB 丟包率。 |
| `sent`、`early` | 已完成封裝的畫面數，以及其中首片有影像資料在較早一批讀取時便已送出的畫面數。純統計模式兩者均為 0。 |
| `backlog_starts` | 啟動期間判斷為積壓的畫面起點數，包含不完整的畫面。原始檔與 `frames` 統計會保留擷取內容。 |
| `sent_span_ms` | 僅統計實際完成封裝的畫面，顯示第一片至最後一片的讀取時間差。 |
| `IDR`、`other` 的 `last_slice_interval_ms` | 僅比較已送出且相機序號相鄰的畫面。依後一張畫面類型分組，計算兩張末片的讀取間隔。`over_30ms` 是超過 30 ms 的次數。 |

`VRX pipe` 的時間來自 VRX 上 Go 工具讀取擷取管線的時刻，受診斷檔緩衝、約 5 ms 輪詢與程序排程影響。若原有接收器日誌已開啟 `KESTREL_PROF`，取樣結束也會列出最近的 `PROF AU` 供比對，這些行可能早於本次取樣。腳本不變更接收器的記錄設定。

## 實機即時轉送

以 USB 連接 VRX 和 Mac，確認 Air Unit 已連線且輸出 720p60。關閉 WebRTC 播放分頁並停止其他擷取或重播。在 QGC 選擇 **UDP h.265 Video Stream**，監聽 `0.0.0.0:5600`。執行下列指令即可使用預設的 30 ms 等待上限。按 Ctrl+C 停止。

```sh
python3 scripts/vrx-hevc.py --udp --paced --qgc --fps 60
```

Mac 透過 SSH 上傳暫用的 ARM64 程式並維持工作階段。VRX 從診斷管線讀取 H.265，收齊整幀後按與重播相同的規則安排發送時間。影像由 VRX 直接經 USB 網路以 RTP/UDP 送往 Mac 的 5600 埠，全程免轉碼，影像封包不經 SSH。`--fixed` 需要預讀，僅適用於檔案重播。

擷取和發送分開執行。讀取時立即記錄時間，佇列最多保留 64 批原始資料（最多 4 MiB）。若佇列滿了，程式會清掉積壓的批次。若資料已比等待上限多滯留超過 100 ms，也會略過該批次。遇到缺口時會顯示 `VRX queue: skipped_reads`，丟棄未完成的畫面，重新確認封包標頭，等可獨立解碼的關鍵幀再恢復。

每約 5 秒查看以下統計。

| 統計 | 用途 |
|---|---|
| `VRX pipe` | 觀察輸入端末片間隔、缺片和已轉送的幀數。 |
| `VRX buffer` | 比對預定等待上限和 `actual_wait_ms`。實際值從整幀到齊的讀取時間算到準備寫出第一包，包含排程及佇列等待。 |
| `VRX output` | 觀察相鄰幀最後一包的寫出間隔。60 fps 目標約 16.67 ms。`over_30ms` 計算長間隔次數，無法據此判定 QGC 掉幀。 |

在 Mac 上按兩分鐘飛行錄影的原始讀取時間模擬即時輸入，30 ms 設定下的 7,191 幀解碼雜湊全部符合重播結果，佇列未跳過資料。該次平均等待 22.67 ms，最長 34.30 ms，7,190 個輸出間隔中有 27 個超過 30 ms。此測試將 RTP 寫入本機檔案，尚未涵蓋 VRX 硬體、USB 傳輸與 QGC 顯示。

### 實機對照組

先啟動 QGC。依序執行，每次用 Ctrl+C 停止後再開始下一次。建議每組至少一分鐘，固定拍攝場景、相機模式、USB 連線、螢幕更新率及 QGC 低延遲設定。

```sh
# 原有 FFmpeg 對照組
python3 scripts/vrx-hevc.py --udp --qgc --fps 60

# Phase 1，Go 收齊畫面再送
python3 scripts/vrx-hevc.py --udp --qgc --fps 60 --native

# Phase 2，Go 逐片送出
python3 scripts/vrx-hevc.py --udp --qgc --fps 60 --slice
```

各模式也可將 `--qgc` 換成 `--check` 或 `--live`，改由 Mac 在 UDP 5601 檢查 360 幀或開啟 SDL2 播放器。實機 `--fps` 設定封裝時鐘和 `--paced` 的目標發送間隔，不會改相機。切換到 720p100 請用 `--fps 100`。

觀察 `early/sent`、幀間隔、序號缺口及解碼錯誤。若要比較端到端延遲，可用高速攝影機同時拍攝計時畫面及 Mac 上的預覽，記錄多次讀值的中位數和 p95。接收端可能仍要取得完整畫面才會解碼。逐片送出不保證能逐片顯示。

## 邊界與限制

- 啟動時只檢查已讀到的資料。最初 50 ms 內若序號至少前進三幀，且相機時間比讀取時間多前進超過 50 ms，便暫停發送舊畫面。待連續兩個相鄰畫面間隔都至少達到相機間隔的一半，才允許從隨後的隨機存取畫面開始轉送。這些閾值是啟發式判斷。若啟動後缺幀或丟棄不完整畫面，也會等新的隨機存取畫面。長時間沒有關鍵畫面的來源可能要等待較久。
- [Go 工具](../scripts/vrx-rtp/)與原有方案共用 [VRX 診斷擷取](../scripts/vrx-hevc.sh)。啟動時交叉編譯並暫存於 VRX，正常退出會清除。沒有更換韌體或安裝常駐服務。沒有實體螢幕時，擷取腳本會啟用當次開機的虛擬 HDMI。
- 參考 [AR8030 解析程式](https://github.com/gehee/kestrel-gnd/blob/73df1622f8c342943a08a982b2f457bd351aca3a/radio/ar8030_link_video.cpp)，以標頭長度及尾碼確認分片到齊，無法確認時以 Annex B 起始碼判定。只支援單一 H.265 碼流。獨立編碼的多路條帶不能拼成同一張畫面。
- Go 轉送 VCL 與 VPS/SPS/PPS，省略 SEI、HUD 及音訊。先等可隨機存取的畫面。取樣若未包含這類畫面，仍可分析統計，解碼測試則需重新取樣。
- [RFC 7798](https://www.rfc-editor.org/rfc/rfc7798.html#section-4) 封裝使用 PT 96、90 kHz 時鐘、每包最多 1200 bytes。大 NAL 用 FU 拆分。整幀共用時間戳，只有幀尾設 Marker。已知後續還有其他片時，整片立即送出。未標示末片時，逐片模式會保留當前 NAL 的最後一包等待邊界，短 NAL 可能因此整片等候。缺片時無法撤回先前已送出的封包。
- 樣本格式以 `FPVRAW1` 加換行起始，後續各筆依序是大端序 64 位元相對微秒、32 位元長度及原始讀取內容。長度 0 為結尾。原始資料含擷取腳本提供的參數集及 AR8030 封包。

## 720p60 實機樣本離線結果

本次 `out/vrx-720p60.fpv` 含約 10 秒讀取資料。前 3.43 ms 有 200 個完整畫面，之後第 201 幀尾片不完整。第 235 至 250 幀依賴缺失的參考畫面。舊版整幀重播雖有 800 個標記，FFmpeg 只解出 784 幀。兩種新模式均從第 251 幀的 IDR 恢復，最後完整畫面是第 834 幀。兩者解出的 584 幀均與直接擷取同段 H.265 的逐幀雜湊一致。第 835 幀在取樣結尾被截斷。

每幀有四片。逐片模式在 526/584 幀提前送出資料，首末片讀取時間差中位數為 10.84 ms。對 583 個連續畫面間隔分類後得到下表。

| 後一幀類型 | 間隔數 | 末片間隔中位數 | 超過 30 ms |
|---|---:|---:|---:|
| IDR | 23 | 53.64 ms | 23 |
| 其他 | 560 | 11.53 ms | 1 |

相機時間戳間隔約 16.66 ms。IDR 每 25 幀出現一次，後續常有多幀集中抵達。這種不均勻現象在送出 UDP 前已可見。需對照接收端原生讀取時間及 QGC 呈現數據，才能區分空中傳輸、暫存檔擷取和播放器各自的影響。
