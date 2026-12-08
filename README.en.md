# MiCam for fnOS — Custom Edition (v1.0.1)

<p align="center">
  <img src="platform/fnos/app/ui/images/icon_256.png" width="108" height="108" alt="MiCam Logo" />
</p>

<p align="center">
  <strong>Low-power, dual-lens live view & 24/7 private local NVR suite for fnOS NAS</strong><br>
  <em>Forked & hardened from <a href="https://github.com/AmigaMeow/micam">AmigaMeow/micam</a> (v0.41.42) · Zero Proprietary Binaries Bundled · 100% On-Premises Privacy</em>
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-AGPLv3-blue.svg" alt="License: AGPLv3"></a>
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.21+-00ADD8.svg" alt="Go 1.21+"></a>
  <a href="https://www.fnnas.com"><img src="https://img.shields.io/badge/fnOS-1.2+-green.svg" alt="fnOS Support"></a>
  <a href="DISCLAIMER.md"><img src="https://img.shields.io/badge/Legal-Disclaimer-orange.svg" alt="Legal Disclaimer"></a>
  <a href="../../releases"><img src="https://img.shields.io/badge/Release-v1.0.1-brightgreen.svg" alt="Release v1.0.1"></a>
  <a href="README.md"><img src="https://img.shields.io/badge/Lang-中文-lightgrey.svg" alt="Chinese Documentation"></a>
</p>

---

> [!IMPORTANT]
> ### ⚖️ Legal Compliance Notice & Non-Affiliation
> 1. **Independent Fork**: This project is an independent, non-commercial open-source fork of [AmigaMeow/micam](https://github.com/AmigaMeow/micam) (AGPL-3.0) for personal research and private home storage. It is **not affiliated with, endorsed by, or sponsored by Xiaomi Inc.**
> 2. **Trademarks**: All trademarks and model designations ("Xiaomi", "Mijia", "CW500", etc.) belong to their respective owners and are used strictly for hardware compatibility descriptions.
> 3. **Zero-Binary Policy**: This repository and its `.fpk` releases contain **no proprietary closed-source binaries** (such as `libmiot_camera_lite.so`). Runtime libraries are fetched on demand from Xiaomi's public open-source repository ([XiaoMi/xiaomi-miloco](https://github.com/XiaoMi/xiaomi-miloco)) or placed manually by the user into persistent app data.
> 4. See **[DISCLAIMER.md](DISCLAIMER.md)** for complete terms.

---

## ✨ What's New in v1.0.0

Built and verified for **dual-lens cameras (e.g., CW500 Dual)** on **low-power x86 fnOS NAS** hardware:

- **Single-Connection FrameHub (Zero-Interruption Recording)**: Maintains a single PPCS camera connection that writes both lenses directly to disk while distributing live preview & thumbnails over a local `0600` Unix socket — watching live feeds never drops recording, with zero leaked streams on disconnect.
- **Responsive Dual-Lens Live View & Synced Replay**: Side-by-side layout on desktop and stacked layout on mobile (`<860px`); unified storage accounting & event DID binding for secondary (`_副摄`) lens directories.
- **60-Minute Segments & Active `.265` Playback**: Supports 30/60-minute recording segments with automatic reload, plus direct playback & thumbnails for actively recording `.265/.264` streams and historical events.
- **Jellyfin-Style Two-Tier Low-CPU Replay**:
  1. **Client-Side HEVC Direct Stream (`direct=1`)**: Remuxes with `ffmpeg -c:v copy -tag:v hvc1` for native browser GPU decoding (~1–3% NAS CPU, lossless quality).
  2. **Intel QSV Hardware Fallback (`h264_qsv`)**: Automatically falls back to Intel Quick Sync full hardware transcoding on browsers without HEVC support (~17–30% NAS CPU).
  - Eliminates background `libx264` cache thrashing, cleans up `<video>` streams on navigation (`stopReplay()`), enforces process-group (`Setpgid`) termination & timeouts across all `ffmpeg` jobs, and accelerates timeline frame-strips via 6-point keyframe seeks.
- **Local Security Hardening**: Binds HTTP strictly to `127.0.0.1:8900` (externally served via fnOS gateway Unix socket), hardens sensitive routes, and locks backup/credential permissions to `0600`.

---

## 🚀 Installation & Hardware Acceleration

### 1. Install via fnOS App Center (Recommended)
1. Download `micam_1.0.1_amd64.fpk` from **[Releases](../../releases)** and verify with `SHA256SUMS.txt`.
2. Open fnOS **App Center → Manual Install** and upload the `.fpk`.
   - *Upgrading over an existing install preserves `/vol1/@appdata/micam/` (`.so` library, credentials, config, and all recordings) and automatically syncs the updated web UI.*

### 2. First-Time Setup on a Fresh NAS (Activating `.so`)
- Open MiCam → **Settings → System** → click **Fetch from Official Repository** to install `libmiot_camera_lite.so` into `/vol1/@appdata/micam/lib/`.
- If offline, place `libmiot_camera_lite.so` manually at `/vol1/@appdata/micam/lib/libmiot_camera_lite.so` (`chmod 644`) and restart MiCam in App Center.

### 3. Enable Intel iGPU Hardware Transcoding on fnOS
Grant the `micam` service user access to `/dev/dri/renderD128` once via SSH/terminal, then restart MiCam:

```bash
sudo usermod -aG render,video micam
```

### 4. Build from Source

```bash
git clone https://github.com/Genrix01/micam-fnos.git
cd micam-fnos
bash build/build-fnos.sh amd64
```

---

## 📄 Credits & License

- Upstream project: [AmigaMeow/micam](https://github.com/AmigaMeow/micam)
- Licensed under **[GNU Affero General Public License v3.0 (AGPL-3.0)](LICENSE)**.
