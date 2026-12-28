# MiCam fnOS 定制优化版（v1.0.3）

<p align="center">
  <img src="platform/fnos/app/ui/images/icon_256.png" width="108" height="108" alt="MiCam Logo" />
</p>

<p align="center">
  <strong>专为飞牛 fnOS 打造的低功耗、双摄同屏、24 小时私有录像与本地回放中心</strong><br>
  <em>基于开源项目 <a href="https://github.com/AmigaMeow/micam">AmigaMeow/micam</a> (v0.41.42) 深度重构与性能/安全加固 · 零闭源库打包 · 100% 本地私有化</em>
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-AGPLv3-blue.svg" alt="License: AGPLv3"></a>
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.21+-00ADD8.svg" alt="Go 1.21+"></a>
  <a href="https://www.fnnas.com"><img src="https://img.shields.io/badge/fnOS-1.2+-green.svg" alt="fnOS Support"></a>
  <a href="DISCLAIMER.md"><img src="https://img.shields.io/badge/Legal-Disclaimer-orange.svg" alt="Legal Disclaimer"></a>
  <a href="../../releases"><img src="https://img.shields.io/badge/Release-v1.0.3-brightgreen.svg" alt="Release v1.0.3"></a>
  <a href="README.en.md"><img src="https://img.shields.io/badge/Lang-English-lightgrey.svg" alt="English Documentation"></a>
</p>

---

> [!IMPORTANT]
> ### ⚖️ 重要法律与合规声明 / Legal Notice
> 1. **独立第三方开源项目**：本项目基于 [AmigaMeow/micam](https://github.com/AmigaMeow/micam) (AGPL-3.0) 分叉并持续定制优化，仅出于个人技术研究与家庭私有存储需求，**与北京小米科技有限责任公司（Xiaomi Inc.）及其关联方不存在任何隶属、合作、赞助、授权或商业背书关系**。
> 2. **商标权属**：“小米”、“米家”、“MI”等商标版权及商誉均归其各自权利人所有。文档及界面中出现的型号名称仅出于客观指代硬件兼容性目的。
> 3. **物理隔离与零分发原则（Zero-Binary Policy）**：本代码库及 Releases 发布的 `.fpk` 安装包中**严禁且绝不包含任何小米官方预编译闭源二进制文件**（如 `libmiot_camera_lite.so`）。运行时所需流媒体组件由用户 NAS 在首次部署时从小米官方公开仓库（[XiaoMi/xiaomi-miloco](https://github.com/XiaoMi/xiaomi-miloco)）按需拉取，或由用户自行离线放置到持久化数据目录。
> 4. 完整免责声明请参阅 **[DISCLAIMER.md](DISCLAIMER.md)**。

---

## ✨ v1.0.0 核心特性与定制优化

相较原版 `v0.41.42`，本定制版针对 **双摄机型（如 CW500 双摄版）** 与 **低功耗 x86 飞牛 NAS** 进行了全链路重构：

### 1. 单连接 FrameHub 架构（边看实时预览，双摄录像 0 中断）
- **一源多用**：`miot_camera.py` 始终只维持 **1 条** 摄像头 PPCS 连接，主摄与副摄并发直存硬盘的同时，通过本机受保护的 Unix Socket（`0600`）向实时预览与缩略图抓帧分发画面。
- **零抢占、零泄漏**：开启/切换实时预览不再踢断后台双摄录像；支持 `(did, channel)` 并发去重与客户端断连秒杀，退出预览后残留进程与上行带宽即时归零。

### 2. 双摄同屏实时预览 & 双摄同步回放
- **自适应响应式双屏**：实时预览与历史回放均支持主摄（云台）+ 副摄（全景）同屏显示；桌面横屏自动左右并排，手机窄屏（`<860px`）自动上下堆叠。
- **双摄同步联动**：回放主画面暂停、倍速与进度拖动自动同步联动副摄画面；副摄的录像占用空间与侦测事件自动合并归属至主设备，消除存储页「未归属目录」与事件跳转错位。

### 3. 60 分钟长分片 & 录制中 `.265` / 历史事件直放
- **减少碎片化**：录像分片支持 30 / 60 分钟选项，修改策略后自动平滑重启录像进程即时生效；支持容量上限、保留天数与最低剩余空间循环覆盖。
- **录制中随时回看**：回放与事件播放器兼容正在写入的 `.265/.264` 裸流，并自动回退匹配已转封装的 `.mkv/.mp4`，告别历史事件与最新分片 404/黑屏。

### 4. Jellyfin 式两级低负载回放（客户端硬解 + Intel 核显兜底）
- **第一级 — 播放端原生 HEVC 直解（Direct Stream，`direct=1`）**：前端自动探测浏览器 HEVC 能力；支持时后端以 `ffmpeg -c:v copy -tag:v hvc1` 无损封装 fMP4 直推给电脑/手机端硬件解码，**NAS CPU 仅 1%~3%、原画质零损耗**。
- **第二级 — Intel 核显 `h264_qsv` 硬解硬转自动兜底**：不支持 HEVC 的浏览器自动无缝降级为 H.264，由 NAS 核显全硬件流水线接管（双摄/事件回放 CPU 仅 ~17%~30%）。
- **彻底治理高负载隐患**：
  - 禁用低功耗环境下的后台偷跑软件转码缓存（杜绝关页后 `libx264` 持续跑满 CPU 与写损硬盘）；
  - 切页、关弹窗与页面卸载自动触发 `stopReplay()`，后端所有 `ffmpeg`/`ffprobe` 统一挂载进程组（`Setpgid`）强杀与超时保护；
  - 时间轴缩略图带重写为最多 6 帧关键帧逐点秒抽拼接（~1.6s 出图），一键导出优先 `-c:v copy` 无损秒导。

### 5. 本地安全加固
- HTTP 服务默认仅绑定 **`127.0.0.1:8900`**，外部仅通过飞牛应用网关 Unix Socket 安全接入，消除局域网未授权直连风险。
- 敏感路径（组件上传/拉取、配置备份）访问加固，备份文件权限收紧为 `0600`。

---

## 🛠️ 架构与零闭源组件隔离原理

```mermaid
flowchart TD
    subgraph 发布物边界 [GitHub 源码 / Releases .fpk]
        A["MiCam 定制版源码<br>(Go + Python + HTML/JS)"] --> B["micam_1.0.0_amd64.fpk<br>(零闭源二进制)"]
        B -.->|严禁打包| C["小米官方闭源库<br>libmiot_camera_lite.so"]
    end

    subgraph NAS 运行时 [飞牛 fnOS 持久化环境]
        B --> D["应用中心手动安装 / 覆盖升级<br>/vol1/@appcenter/micam/"]
        D --> E["首次安装激活流媒体组件<br>设置 -> 从官方仓库拉取 / 手动上传"]
        E --> F["持久化保存于数据目录<br>/vol1/@appdata/micam/lib/"]
        F --> G["FrameHub 单连接复用<br>主+副摄直存 + Unix Socket 实时分发"]
    end
```

---

## 🚀 安装、迁移与升级指南

### 方式一：飞牛应用中心安装 `.fpk`（推荐）
1. 前往本仓库 **[Releases 页面](../../releases)** 下载最新的 `micam_1.0.3_amd64.fpk`（可对照 `SHA256SUMS.txt` 校验完整性）。
2. 打开飞牛 NAS 桌面 → **应用中心** → 点击右上角 **手动安装** → 上传 `.fpk` 完成安装或覆盖升级。

> [!TIP]
> **覆盖升级说明**：已有 MiCam 的 NAS 直接上传新版 `.fpk` 覆盖升级即可，**持久化目录 `/vol1/@appdata/micam/` 中的 `.so` 组件、小米授权、策略配置及全部历史录像均会自动保留，无需重装**。升级脚本会自动同步新版前端页面，升级完成后浏览器按 `Ctrl + F5` 强刷即可。

---

### 📦 首次安装 / 换新 NAS 激活流媒体组件（必看）

由于本仓库和 `.fpk` 严格遵循零闭源打包原则，**首次在全新 NAS 上安装后**，需按以下任一方式激活 `libmiot_camera_lite.so`：

1. **页面一键拉取（最简单）**：
   - 打开 MiCam → 进入 **设置 → 系统 → 开源合规与流媒体组件** → 点击 **「从官方仓库拉取」**，程序会自动从小米官方开源仓库（[XiaoMi/xiaomi-miloco](https://github.com/XiaoMi/xiaomi-miloco)）下载并安装至 `/vol1/@appdata/micam/lib/`，拉取完成后即刻激活。
2. **离线手动放置（适合网络无法直连 GitHub 时）**：
   - 自行从 [XiaoMi/xiaomi-miloco](https://github.com/XiaoMi/xiaomi-miloco) 获取 `linux/x86_64` 对应的 `libmiot_camera_lite.so`；
   - 在 MiCam 页面选择 **离线上传**，或通过 SSH 放入 `/vol1/@appdata/micam/lib/libmiot_camera_lite.so` 并确保可读（`chmod 644`）；
   - 到飞牛应用中心 **停用 → 启用** MiCam 即可生效。
3. **绑定小米账号**：在 MiCam **账号** 页面通过官方 OAuth2 通道完成扫码授权绑定，摄像头即可上线并开启双摄并发录像。

---

### ⚡ 开启两级硬件加速（强烈推荐）

#### 1. 解锁飞牛 NAS Intel 核显硬解/硬编（所有浏览器通吃）
飞牛应用中心默认创建的 `micam` 运行用户不在显卡设备组内，导致无法调用 `/dev/dri/renderD128`（GPU 始终为 0%）。在飞牛终端或 SSH 执行一次即可解锁：

```bash
sudo usermod -aG render,video micam
```

执行后到飞牛应用中心 **停用 → 启用** MiCam，程序会自动探测并启用 **`h264_qsv`** 全硬件加速流水线。

#### 2. 开启浏览器端 HEVC 直解（NAS 零转码，CPU ~1%~3%）
- **iPhone / iPad / Mac（Safari）**：开箱即用，打开回放自动走 `direct=1` 直解。
- **Windows（Edge / Chrome）**：
  1. 安装微软官方「HEVC 视频扩展」（先尝试 Win+R 运行 `ms-windows-store://pdp/?ProductId=9n4wgh0z6vhq` 获取免费 OEM 版，若不可用可在 Microsoft Store 搜索安装零售版）；
  2. 确保浏览器设置中已开启 **硬件加速 / 图形加速**，彻底退出并重开浏览器即可自动生效。

---

### 方式二：高级用户 SSH 增量热更新与回滚
每次 Release 除 `.fpk` 外，还会附带独立产物（`micamd-linux-amd64`、`index.html`、`miot_camera.py`、`miot_mjpeg.py`）：

```bash
# 1. 备份当前运行文件（随时可回滚）
cp -f /vol1/@appcenter/micam/server/micamd /vol1/@appcenter/micam/server/micamd.bak
cp -f /vol1/@appcenter/micam/www/index.html /vol1/@appcenter/micam/www/index.html.bak

# 2. 替换新版二进制与前端（示例）
chmod +x micamd-linux-amd64
mv -f micamd-linux-amd64 /vol1/@appcenter/micam/server/micamd
cp -f index.html /vol1/@appcenter/micam/www/index.html
cp -f index.html /vol1/@appdata/micam/web/index.html

# 3. 在飞牛应用中心「停用 -> 启用」MiCam，浏览器按 Ctrl+F5 刷新
```

---

### 方式三：源码交叉编译与构建 `.fpk`

```bash
# 1. 克隆本仓库
git clone https://github.com/Genrix01/micam-fnos.git
cd micam-fnos

# 2. 在 Linux 环境下直接打包完整 .fpk 安装包
bash build/build-fnos.sh amd64
# 产物位于 dist/micam_1.0.3_amd64.fpk

# 或仅交叉编译后端二进制
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w -X main.appVersion=1.0.3" \
  -o build/micamd-linux-amd64 ./cmd/micamd
```

---

> [!TIP]
> **断网自动重连与 DNS 避坑建议**：部分家用路由器会丢弃 IPv6 (`AAAA`) DNS 查询导致闭源流媒体库内部 3 秒请求超时（日志报 `curl_easy_perform failed, 28`）。本版已内置双层断流看门狗与 glibc DNS 快速退避参数，同时强烈建议在飞牛 **系统设置 → 网络设置 → DNS 设置** 开启手动 DNS，填写 **`223.5.5.5`**（备用 **`119.29.29.29`**），可彻底杜绝断网后解析超时。

---

## 📋 版本演进

| 版本 | 说明 |
| :--- | :--- |
| **v1.0.3** | 修复多机位同名录像去重与录像清理安全校验：`handleRecDates` / `handleRecList` 去重键补全设备与日期维度，消除双摄同秒开录时副摄统计遗漏；`handleRecordCleanup` 与 `handleCleanupPreview` 启用严格 JSON/时间范围校验、修复 `allPools=false` 被误判为全池及删除失败计入释放空间的问题，并修复回放页清理预览路径与估算失败拦截。 |
| **v1.0.2** | 修复时间轴「假漏录黑洞」与回放倍速偏差：`miot_camera.py` 封盘改按实测真实帧率写入精准 PTS（解决默认 25fps 把 15fps 60 分钟录像压缩成 45 分钟）；`replay.go` 改用「文件名起止墙钟时间」替代 260KB/s 误算并扩大 `ffprobe` 排队上限，兼容历史错封老 `.mkv` 按比例精准寻道，孤立 `.265` 自动封装改用同盘原子重命名（零大内存拷贝）。 |
| **v1.0.1** | 修复监控断网后 sidecar 假活不自动重连问题：新增 Python/Go 双层断流与 `[status] 1` 看门狗、5 秒 C 库释放防死锁、断线必清残留 `hub.sock`、重连强制刷新最新局域网 IP、OAuth 异常自动续签，并注入 glibc DNS 快速退避参数缓解家用路由器 AAAA 超时。 |
| **v1.0.0** | 首个完整实测稳定里程碑（基于上游 `AmigaMeow/micam v0.41.42` 分叉重构）：集成单连接 FrameHub 零断录、双摄同屏预览与同步回放、60 分钟长分片、录制中 `.265` / 事件直放、Jellyfin 式 Direct Stream + Intel QSV 核显两级加速、副摄存储/事件归属合并、本地安全加固与标准 `.fpk` 安装包。 |

---

## 🙏 致谢与开源许可证

- 上游原项目：[AmigaMeow/micam](https://github.com/AmigaMeow/micam)
- 本项目继续遵循 **[GNU Affero General Public License v3.0 (AGPL-3.0)](LICENSE)** 协议开源，严禁闭源商业分发。
