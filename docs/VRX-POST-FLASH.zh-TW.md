# Ascent VRX Pro 重刷 fpvOS 後的操作清單

適用於 **Ascent VRX Pro 從 microSD 開機、Ascent Lite+ 保留原廠韌體、Mac 透過 USB 收看**。以下以實測的 fpvOS `2026.11.beta1` 為基準。目標是讓 VRX 直接把 **720p100 H.265** 送到 Mac 的 QGroundControl **UDP 5600**。

| 時機 | 要做的事 |
|---|---|
| 已經重刷 | 從第 1 步開始。沒有備份也可以重新設定。 |
| 還沒重刷 | 先看文末的[重刷前備份](#重刷前備份)。 |
| 只是關機再開 | 已儲存的公鑰和相機模式會保留。直接執行第 4 步。 |

## 1. 恢復 USB 與 SSH 連線

- [ ] 先讓 Air Unit 保持關機。插入新卡、啟動 VRX，等首次初始化和可能的自動重啟完成。
- [ ] 用可傳資料的 USB 線接上 Mac。VRX 位址為 `192.168.3.1`，Mac 通常會取得 `192.168.3.200` 至 `192.168.3.209`。
- [ ] 在 Mac 終端機執行下列指令，確認系統版本與必要工具。本文的指令都從 Mac 執行。

```sh
ssh root@192.168.3.1 'cat /etc/os-release; uname -m; command -v ffmpeg; strings /usr/bin/kestrel-gnd | grep -F /tmp/vdump.req'
```

這版 VRX Pro 的預設密碼是 `fpvos`。其他版本請查該映像的 [USB 登入說明](INSTALL.md#connecting-over-usb-advanced)。預期看到 `aarch64`、FFmpeg 路徑及 `/tmp/vdump.req`。缺少任一項時，先確認映像相容性。

若出現 **REMOTE HOST IDENTIFICATION HAS CHANGED**，先確認連的是剛重刷的同一台 USB 裝置，核對新主機金鑰指紋。只有確認變更原因後，才執行 `ssh-keygen -R 192.168.3.1` 清除舊紀錄，再重試連線。

## 2. 恢復 SSH 公鑰登入（建議）

- [ ] 選用 Mac 上已有對應私鑰的公鑰。以下以 `~/.ssh/id_ed25519.pub` 為例，若使用其他金鑰，請替換路徑並在 Mac 的 SSH 設定中指定對應的身分。
- [ ] 執行第一行時輸入一次 VRX 密碼。第二行應直接印出 `SSH_OK`。

```sh
ssh-copy-id -i ~/.ssh/id_ed25519.pub root@192.168.3.1
ssh -o BatchMode=yes -o ControlPath=none -o PreferredAuthentications=publickey root@192.168.3.1 'echo SSH_OK'
```

VRX 只需要公鑰，私鑰留在 Mac。若要沿用備份的 `authorized_keys`，先逐筆確認仍應授權的公鑰，只安裝需要的項目。沒有公鑰時也可以繼續，在互動式終端機輸入 VRX 密碼。

## 3. 恢復相機模式與時區

- [ ] **沒有 HDMI 螢幕時**，先執行以下指令，等約 5 秒後用 Mac 瀏覽器開啟 [VRX 的 LIVE 畫面](http://192.168.3.1/)。透過這個畫面看選單，用 VRX 實體按鍵操作。已接 HDMI 可跳過此項。

```sh
ssh root@192.168.3.1 'echo on > /sys/class/drm/card0-HDMI-A-1/status'
```

- [ ] 桌面測試時先用風扇持續為 Air Unit 散熱，再接通電源。先前此機曾回報 109°C，若再次過熱就停止測試並斷電冷卻。可參考 [CADDX 散熱說明](https://wiki.caddxfpv.com/en/Avatar-HD-Series/manual/faq)。
- [ ] 等 Air Unit 連線。已配對的原廠 Air Unit 通常會自動連回，若從未配對才需[執行配對](GUIDE.md#binding-an-air-unit)。
- [ ] 在 VRX 按 **OK → AIR UNIT → VIDEO → Video Mode → 720p100 → OK**。最後一次 OK 才會套用。若註記為待套用或沒有出現 VIDEO，請確認連線和選項。
- [ ] 如有需要，在選單重設時區，或比對備份與新版 `/etc/kestrel/time.conf` 的 `TZ`。設定完成後關閉網頁預覽。
- [ ] 在 Mac 核對儲存值和實際解碼量。

```sh
ssh root@192.168.3.1 'grep -E "^sky_.*_ch0_(w|h|fps):" /etc/kestrel/kestrel-gnd.yaml; grep "pictures out in" /tmp/kestrel-gnd.log | tail -3'
```

同一台 Air Unit 的三個欄位應為 `ch0_w: 1280`、`ch0_h: 720`、`ch0_fps: 120`。Ascent 用 **120** 作為 **720p100** 的設定代碼。實測應接近 **5 秒 500 幀**。識別碼依配對裝置而異。跨版本請保留新版預設值，透過選單恢復所需設定即可。`camera_period_us_720p100` 由系統自行量測。

## 4. 每次啟動 QGroundControl 直送

- [ ] 在 Mac 開啟 QGroundControl，確認影像來源為 **UDP h.265 Video Stream**，位址 **`0.0.0.0:5600`**，開啟 **Low Latency Mode**。原本的 Mac 設定通常仍在。
- [ ] 確認 VRX 與 Air Unit 已通電並連線，關閉其他擷取程序。Mac 需要 Python 3、OpenSSH 和 Go。在 fpvOS 專案根目錄執行以下指令。

```sh
python3 scripts/vrx-hevc.py --udp --qgc --fps 100
```

- [ ] 確認終端機顯示 `VRX sending RTP/H.265 to 192.168.3.xxx:5600`，且 QGroundControl 有持續更新的畫面。保留終端機，結束時按 **Ctrl+C**。若訊號中斷後程序已退出，恢復連線後再執行一次。

`--fps 100` 設定 RTP 時間戳，相機模式由第 3 步決定。`--udp` 讓 VRX 直接送影像到 Mac 的 USB 位址。SSH 只負責上傳暫存程式與啟停控制。每次啟動時，腳本會視需要啟用虛擬 HDMI，並將標頭清理程式放在 VRX 的 `/tmp`。正常退出會移除程式，重開機會清除暫存狀態。無須改開機腳本或刷寫 Air Unit。

## 沒有畫面時

1. **SSH 登入失敗**：先重做第 1、2 步。若無實體螢幕且 VRX 卡在等待顯示器，執行第 3 步的虛擬 HDMI 指令。
2. **想分辨是 VRX 還是 QGC 的問題**：先停止 5600 轉送，在 Mac 安裝 FFmpeg 後執行下列測試。它改用 UDP 5601，不儲存影片。解出 360 幀後會自動結束，再依第 4 步重開 QGC 轉送。

   ```sh
   python3 scripts/vrx-hevc.py --udp --check --fps 100
   ```

3. **測試通過但 QGC 沒畫面**：確認選的是 H.265，執行 `lsof -nP -iUDP:5600` 確認由 QGroundControl 監聽，並檢查 macOS 本機網路權限。若要用 SDL2 比較，請看[其他播放模式及依賴套件](VRX-HEVC.md#direct-udp-from-the-vrx)。

## 重刷前備份

[整張卡重刷會清除設定與錄影](INSTALL.md#updating)。先另存需要的 DVR 影片，再執行以下指令。它會在 Mac 家目錄建立獨立備份資料夾，不會修改 VRX。

```sh
(
  set -e
  umask 077
  backup=$(mktemp -d "$HOME/fpvos-backup.XXXXXXXX")
  echo "$backup"
  ssh root@192.168.3.1 'cat /etc/kestrel/kestrel-gnd.yaml' > "$backup/kestrel-gnd.yaml"
  ssh root@192.168.3.1 'cat /etc/kestrel/time.conf' > "$backup/time.conf"
  ssh root@192.168.3.1 'if test -f /root/.ssh/authorized_keys; then cat /root/.ssh/authorized_keys; fi' > "$backup/authorized_keys"
  test -s "$backup/kestrel-gnd.yaml" && test -s "$backup/time.conf" && ls -l "$backup"
)
```

確認備份成功再刷卡。若未設定 SSH 公鑰，`authorized_keys` 可能是空檔。Mac 上另保留 `scripts/vrx-hevc.py`、`scripts/vrx-hevc.sh`、`scripts/vrx-udp.sh`、`scripts/vrx-strip.go`，以及 SDL2 用的 `scripts/vrx-live.c`。這些本機工具不在 VRX 映像內。
