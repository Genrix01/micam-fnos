#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""MiCam 官方通道拉流 sidecar（2026-10-11）。

为什么是 Python 而不是 Go：
  · libmiot_camera_lite 是 C ABI 的 .so，Go 调它需要 cgo
  · 本项目【没有 C 编译器】，且文档明确「不要引入 cgo」
  · 官方 Miloco 本身就是 Python（ctypes 调同一个库）
  => 用 Python sidecar，输出 MJPEG 给 Go 主程序读取

用法:
  python3 miot_camera.py --token <access_token> --did <did> --model <model> \
                         --ip <lan_ip> --channel 1 --out -

输出: multipart/x-mixed-replace 的 MJPEG 到 stdout（--out -）
      或写到文件（--out /path/to.mjpeg）

退出码:
  0  正常结束
  2  库不可用
  3  初始化失败
  4  创建摄像头失败
  5  启动失败
"""
import argparse, ctypes, os, queue, signal, socket, struct, subprocess, sys, threading, time
from ctypes import (CDLL, CFUNCTYPE, POINTER, Structure, byref, c_bool,
                    c_char_p, c_int, c_uint8, c_uint32, c_uint64, c_void_p)

# ---------- C 结构（对齐官方 camera.py） ----------

class CameraInfo(Structure):
    _fields_ = [("did", c_char_p), ("model", c_char_p), ("ip", c_char_p),
                ("channel_count", c_uint8)]

class CameraConfig(Structure):
    _fields_ = [("video_qualities", POINTER(c_uint8)),
                ("enable_audio", c_bool), ("pin_code", c_char_p)]

class FrameHeader(Structure):
    _fields_ = [("codec_id", c_uint32), ("length", c_uint32), ("timestamp", c_uint64),
                ("sequence", c_uint32), ("frame_type", c_uint32), ("channel", c_uint8)]

LOG_CB  = CFUNCTYPE(None, c_int, c_char_p)
STAT_CB = CFUNCTYPE(None, c_int)
RAW_CB  = CFUNCTYPE(None, POINTER(FrameHeader), POINTER(c_uint8))

# ---------- 库加载 ----------

def find_lib(explicit=None):
    import glob
    cands = []
    if explicit:
        cands.append(explicit)
    if os.environ.get("MICAM_MIOT_LIB"):
        cands.append(os.environ["MICAM_MIOT_LIB"])
    if os.environ.get("TRIM_APPDEST"):
        cands.append(os.path.join(os.environ["TRIM_APPDEST"], "lib", "libmiot_camera_lite.so"))
    if os.environ.get("TRIM_PKGVAR"):
        cands.append(os.path.join(os.environ["TRIM_PKGVAR"], "lib", "libmiot_camera_lite.so"))
    here = os.path.dirname(os.path.abspath(__file__))
    cands += [
        os.path.join(here, "libmiot_camera_lite.so"),
        os.path.join(here, "..", "third_party", "miloco", "libmiot_camera_lite.so"),
        os.path.join(here, "..", "lib", "libmiot_camera_lite.so"),
    ]
    cands += glob.glob("/vol*/@appcenter/micam/lib/libmiot_camera_lite.so")
    cands += glob.glob("/vol*/@appdata/micam/lib/libmiot_camera_lite.so")
    cands += [
        "/usr/local/lib/libmiot_camera_lite.so",
        "/usr/lib/libmiot_camera_lite.so",
    ]
    for p in cands:
        if p and os.path.exists(p):
            return os.path.abspath(p)
    return None


class MiotCamera:
    """libmiot_camera_lite 的最小封装。"""

    # 帧率/尺寸由库决定，这里只负责把 NAL 数据吐出来
    def __init__(self, lib_path, host, client_id, token):
        self.lib = CDLL(lib_path)
        self._bind()
        self._logs = []
        self._logref = LOG_CB(self._on_log)
        self.lib.miot_camera_set_log_handler(self._logref)
        rc = self.lib.miot_camera_init(host.encode(), client_id.encode(), token.encode())
        if rc != 0:
            raise RuntimeError("miot_camera_init 返回 %d" % rc)

        self._on_frame = None
        self._on_status_cb = None
        self._statref = STAT_CB(self._on_status)
        self._rawref = RAW_CB(self._on_raw)

    def _bind(self):
        L = self.lib
        L.miot_camera_set_log_handler.argtypes = [LOG_CB]; L.miot_camera_set_log_handler.restype = None
        L.miot_camera_init.argtypes = [c_char_p, c_char_p, c_char_p]; L.miot_camera_init.restype = c_int
        L.miot_camera_new.argtypes = [POINTER(CameraInfo)]; L.miot_camera_new.restype = c_void_p
        L.miot_camera_free.argtypes = [c_void_p]; L.miot_camera_free.restype = None
        L.miot_camera_start.argtypes = [c_void_p, POINTER(CameraConfig)]; L.miot_camera_start.restype = c_int
        L.miot_camera_stop.argtypes = [c_void_p]; L.miot_camera_stop.restype = c_int
        L.miot_camera_status.argtypes = [c_void_p]; L.miot_camera_status.restype = c_int
        L.miot_camera_version.argtypes = []; L.miot_camera_version.restype = c_char_p
        L.miot_camera_register_status_changed.argtypes = [c_void_p, STAT_CB]
        L.miot_camera_register_status_changed.restype = c_int
        L.miot_camera_register_raw_data.argtypes = [c_void_p, RAW_CB, c_uint8]
        L.miot_camera_register_raw_data.restype = c_int

    def _on_log(self, level, msg):
        try:
            s = msg.decode("utf-8", "ignore")
            self._logs.append(s)
            sys.stderr.write("[lib] %s\n" % s)
            sys.stderr.flush()
        except Exception:
            pass

    def _on_status(self, st):
        sys.stderr.write("[status] %d\n" % st)
        sys.stderr.flush()
        cb = getattr(self, "_on_status_cb", None)
        if cb:
            try:
                cb(int(st))
            except Exception:
                pass

    def _on_raw(self, hdr, data):
        if not self._on_frame:
            return
        try:
            h = hdr.contents
            # 官方 types.py: VIDEO_H264=4, VIDEO_H265/HEVC=5
            # frame_type: FRAME_P=0, FRAME_I=1（关键帧）
            if h.codec_id not in (4, 5):
                return
            buf = ctypes.string_at(data, h.length)
            self._on_frame(h.codec_id, h.channel, h.timestamp, buf)
        except Exception as e:
            sys.stderr.write("[raw] %s\n" % str(e)[:80])

    def version(self):
        try:
            v = self.lib.miot_camera_version()
            return v.decode() if v else "?"
        except Exception:
            return "?"

    def open(self, did, model, ip, channel, qualities, audio=False):
        """创建并注册回调。

        ⚠️ 关键（2026-10-11 实测）：
            register_raw_data 的第 3 个参数是【通道号】，必须逐通道注册。

            官方 camera.py:508 __register_raw_data_async(channel) 就是这么做的：
                for ch in range(channel_count):
                    register_raw_data(inst, cb, ch)

            我们原来只注册 channel=0 -> 永远只收到一路，
            这正是「双摄识别不到」的根因。

            实测（isa.camera.hlmax）：
                注册 ch0 -> 247 帧
                注册 ch1 -> 232 帧
                两路都是 2560x1440，内容不同（一个是枪机、一个是球机）
        """
        self.info = CameraInfo(did.encode(), model.encode(), ip.encode() if ip else None, channel)
        self.inst = self.lib.miot_camera_new(byref(self.info))
        if not self.inst:
            raise RuntimeError("miot_camera_new 失败")
        self.lib.miot_camera_register_status_changed(self.inst, self._statref)

        # 逐通道注册（channel_count >= 1 时注册 0..channel-1）
        nch = max(1, int(channel or 1))
        self._rawrefs = []
        for ch in range(nch):
            def make_cb(channel_idx):
                def _cb(hdr, data):
                    return self._on_raw_ch(channel_idx, hdr, data)
                return RAW_CB(_cb)
            ref = make_cb(ch)
            # 必须保持引用，否则会被 GC 回收导致崩溃
            self._rawrefs.append(ref)
            self.lib.miot_camera_register_raw_data(self.inst, ref, ch)
        return self.inst

    def _on_raw_ch(self, reg_channel, hdr, data):
        """按注册通道分发回调。"""
        if not self._on_frame:
            return
        try:
            h = hdr.contents
            if h.codec_id not in (4, 5):
                return
            buf = ctypes.string_at(data, h.length)
            # 用帧自带的 channel 优先；为 0 时用注册时的通道号
            ch = h.channel if h.channel else reg_channel
            self._last_frame_type = h.frame_type
            self._on_frame(h.codec_id, ch, h.timestamp, buf)
        except Exception as e:
            sys.stderr.write("[raw] %s\n" % str(e)[:80])

    def start(self, qualities, audio=False, channel_count=1):
        """启动。

        ⚠️ qualities 数组格式必须与官方一致（2026-10-11 修正）：
            官方 camera.py:211-217
                video_qualities = [q for _ in range(channel_count)]
                video_qualities.append(0)          # 终止符
                (c_uint8 * (channel_count + 1))(*video_qualities)

            我们原来只传一个值、没有终止符 -> 库按 channel_count+1 读越界。
        """
        nch = max(1, int(channel_count or 1))
        if len(qualities) == 1:
            vals = list(qualities) * nch
        else:
            vals = list(qualities)
        vals = vals[:nch] + [0]          # 每通道一个 + 终止 0
        q = (c_uint8 * len(vals))(*vals)
        cfg = CameraConfig(ctypes.cast(q, POINTER(c_uint8)), audio, None)
        return self.lib.miot_camera_start(self.inst, byref(cfg))

    def stop(self):
        try:
            self.lib.miot_camera_stop(self.inst)
        except Exception:
            pass

    def free(self):
        try:
            self.lib.miot_camera_free(self.inst)
        except Exception:
            pass


class FrameHub:
    """本机 Unix Socket 实时帧广播中心（0600 仅本机可访问）。

    协议：
      客户端 -> Hub: 文本行 "SUB <1|2>\\n"（1=主摄ch0，2=副摄ch1，支持随时切镜头）
      Hub -> 客户端: 7字节头 struct(">BBBI", 0xAA, codec, ch, length) + length字节裸帧
    """

    def __init__(self, sock_path):
        self.sock_path = sock_path
        self._stop = threading.Event()
        self._lock = threading.Lock()
        self._clients = {}       # cid -> {"ch": int, "q": Queue}
        self._next_cid = 1
        self._gop = {}           # ch -> {"bytes": int, "pkts": [bytes, ...]}
        self._srv = None
        self._thread = None

    def start(self):
        parent = os.path.dirname(os.path.abspath(self.sock_path))
        if parent:
            os.makedirs(parent, exist_ok=True)
        try:
            if os.path.exists(self.sock_path):
                os.remove(self.sock_path)
        except Exception:
            pass
        srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        srv.bind(self.sock_path)
        try:
            os.chmod(self.sock_path, 0o600)
        except Exception:
            pass
        srv.listen(16)
        srv.settimeout(0.5)
        self._srv = srv
        self._thread = threading.Thread(target=self._accept_loop, daemon=True)
        self._thread.start()
        sys.stderr.write("[hub] 帧广播中心已启动: %s\n" % self.sock_path)
        sys.stderr.flush()

    def stop(self):
        self._stop.set()
        if self._srv:
            try:
                self._srv.close()
            except Exception:
                pass
            self._srv = None
        with self._lock:
            for c in list(self._clients.values()):
                try:
                    c["q"].put_nowait(None)
                except Exception:
                    pass
            self._clients.clear()
        try:
            if os.path.exists(self.sock_path):
                os.remove(self.sock_path)
        except Exception:
            pass

    def _is_keyframe(self, codec, data, frame_type):
        if frame_type == 1:
            return True
        if len(data) < 6:
            return False
        # 检查 Annex-B 起始码后的 NAL 类型（HEVC VPS=32/SPS=33/IDR=19,20；H264 SPS=7/IDR=5）
        idx = 0
        limit = min(len(data) - 5, 128)
        while idx < limit:
            if data[idx] == 0 and data[idx + 1] == 0:
                if data[idx + 2] == 1:
                    nal_b = data[idx + 3]
                    idx += 3
                elif data[idx + 2] == 0 and data[idx + 3] == 1:
                    nal_b = data[idx + 4]
                    idx += 4
                else:
                    idx += 1
                    continue
                if codec == 4:
                    nt = nal_b & 0x1F
                    if nt in (5, 7):
                        return True
                else:
                    nt = (nal_b >> 1) & 0x3F
                    if nt in (19, 20, 32, 33):
                        return True
            idx += 1
        return False

    def publish(self, codec, ch, data, frame_type=0):
        if self._stop.is_set() or not data:
            return
        pkt = struct.pack(">BBBI", 0xAA, int(codec) & 0xFF, int(ch) & 0xFF, len(data)) + data
        is_key = self._is_keyframe(codec, data, frame_type)
        with self._lock:
            g = self._gop.get(ch)
            if g is None or is_key:
                g = {"bytes": len(pkt), "pkts": [pkt]}
                self._gop[ch] = g
            else:
                if len(g["pkts"]) < 90 and g["bytes"] + len(pkt) <= 3 * 1024 * 1024:
                    g["pkts"].append(pkt)
                    g["bytes"] += len(pkt)
            targets = [c["q"] for c in self._clients.values() if c["ch"] == ch]
        for q in targets:
            try:
                if q.full():
                    try:
                        q.get_nowait()
                    except queue.Empty:
                        pass
                q.put_nowait(pkt)
            except Exception:
                pass

    def _accept_loop(self):
        while not self._stop.is_set() and self._srv is not None:
            try:
                conn, _ = self._srv.accept()
            except socket.timeout:
                continue
            except Exception:
                break
            t = threading.Thread(target=self._handle_client, args=(conn,), daemon=True)
            t.start()

    def _handle_client(self, conn):
        cid = None
        q = queue.Queue(maxsize=96)
        stop_c = threading.Event()
        try:
            conn.settimeout(5.0)
            f = conn.makefile("r", encoding="utf-8", errors="ignore")
            first = f.readline()
            if not first:
                return
            ch = self._parse_sub(first)
            with self._lock:
                cid = self._next_cid
                self._next_cid += 1
                self._clients[cid] = {"ch": ch, "q": q}
                seed = list(self._gop.get(ch, {}).get("pkts", []))
            for pkt in seed:
                try:
                    q.put_nowait(pkt)
                except Exception:
                    break

            def cmd_reader():
                try:
                    conn.settimeout(None)
                    while not self._stop.is_set() and not stop_c.is_set():
                        line = f.readline()
                        if not line:
                            break
                        new_ch = self._parse_sub(line)
                        with self._lock:
                            if cid in self._clients:
                                self._clients[cid]["ch"] = new_ch
                            new_seed = list(self._gop.get(new_ch, {}).get("pkts", []))
                        # 清空旧通道积压并灌入新通道最新关键帧 GOP
                        while not q.empty():
                            try:
                                q.get_nowait()
                            except queue.Empty:
                                break
                        for pkt in new_seed:
                            try:
                                q.put_nowait(pkt)
                            except Exception:
                                break
                except Exception:
                    pass
                finally:
                    stop_c.set()
                    try:
                        q.put_nowait(None)
                    except Exception:
                        pass

            rt = threading.Thread(target=cmd_reader, daemon=True)
            rt.start()

            while not self._stop.is_set() and not stop_c.is_set():
                try:
                    pkt = q.get(timeout=1.0)
                except queue.Empty:
                    continue
                if pkt is None:
                    break
                conn.sendall(pkt)
        except Exception:
            pass
        finally:
            stop_c.set()
            if cid is not None:
                with self._lock:
                    self._clients.pop(cid, None)
            try:
                conn.close()
            except Exception:
                pass

    @staticmethod
    def _parse_sub(line):
        parts = line.strip().split()
        if len(parts) >= 2:
            try:
                return max(0, int(parts[1]) - 1)
            except ValueError:
                pass
        return 0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--lib")
    ap.add_argument("--host", default="mico.api.mijia.tech")
    ap.add_argument("--client-id", default="2882303761520431603")
    ap.add_argument("--token", required=True)
    ap.add_argument("--did", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--ip", default="")
    ap.add_argument("--channel", type=int, default=1,
                    help="输出第几个镜头（1 起；0 表示全部镜头并发录制）。双摄机型 1=球机主摄/2=固定副摄/0=双摄同时录")
    ap.add_argument("--channels", type=int, default=2,
                    help="设备总通道数（注册多少个 raw_data 回调）。双摄填 2")
    ap.add_argument("--quality", default="1", help="逗号分隔的画质档位，官方默认 1(LOW)")
    ap.add_argument("--out", default="-", help="输出路径，- 表示 stdout")
    ap.add_argument("--out2", default="", help="双摄并发录制时第 2 镜头输出目录（可选）")
    ap.add_argument("--hub-sock", default="", help="可选：开启本机 Unix Socket 帧广播路径，实现边看预览边录 0 中断")
    ap.add_argument("--segment", type=int, default=0,
                    help="按秒切分输出文件（>0 时生效，需配合 --out 目录）")
    ap.add_argument("--segment-format", default="mkv",
                    help="分片格式: mkv（内部调用 ffmpeg 转封装）或 raw（裸 .265）")
    ap.add_argument("--probe", action="store_true", help="只初始化并报告，不拉流")
    ap.add_argument("--ffmpeg", default="/usr/bin/ffmpeg", help="分片转封装用的 ffmpeg")
    args = ap.parse_args()

    lib_path = find_lib(args.lib)
    if not lib_path:
        sys.stderr.write("找不到 libmiot_camera_lite.so\n")
        return 2
    sys.stderr.write("[init] lib=%s\n" % lib_path)

    try:
        cam = MiotCamera(lib_path, args.host, args.client_id, args.token)
    except Exception as e:
        sys.stderr.write("[init] 失败: %s\n" % e)
        return 3

    sys.stderr.write("[init] 库版本 %s\n" % cam.version())

    try:
        nch = max(1, int(args.channels))
        cam.open(args.did, args.model, args.ip, nch, [])
    except Exception as e:
        sys.stderr.write("[open] 失败: %s\n" % e)
        return 4

    if args.probe:
        print("lib=%s version=%s init=ok open=ok" % (lib_path, cam.version()))
        cam.free()
        return 0

    _q = [int(x) for x in args.quality.split(",") if x.strip()] or [3]
    _nch = max(1, int(args.channels))
    rc = cam.start((_q * _nch)[:_nch], channel_count=_nch)
    sys.stderr.write("[start] rc=%d\n" % rc)
    if rc != 0:
        # 停止 + 报告
        cam.stop(); cam.free()
        return 5

    # ===== 输出：stdout / 单文件 / 按时间分片 =====
    #
    # ⚠️ 为什么分片要落【文件】而不是管道给 ffmpeg（2026-10-11 实测）：
    #
    #   ffmpeg 从管道读裸 H265 时无法 seek，探测不到 SPS/PPS：
    #     "Could not find codec parameters ... unspecified size"
    #   即使把 probesize/analyzeduration 加到 20M 也没用（管道不可 seek）。
    #
    #   先落文件再转封装则完全正常（实测 2MB .265 -> 2.08MB .mkv）。
    #
    #   所以：sidecar 自己写原始 .265 分片，写完一个就用 ffmpeg 转成 mkv，
    #   再删掉 .265。这是官方 Miloco 的做法（它也是落文件）。
    # 支持单通道或双摄全通道并发分片落盘（--channel 0 时 ch0 -> --out，ch1 -> --out2）
    segs = {}
    seg_locks = {}
    remux_threads = []
    remux_threads_lock = threading.Lock()

    def get_base_for_ch(ch):
        if ch == 0:
            return args.out
        if args.out2:
            return args.out2
        # 未显式传 --out2 时，在同级建 <设备名>_副摄 目录
        norm = os.path.normpath(args.out)
        parts = os.path.split(norm)
        if len(parts[1]) == 10 and parts[1].count("-") == 2:
            dev_dir = parts[0]
            return os.path.join(dev_dir + "_副摄", parts[1])
        return norm + "_副摄"

    def get_seg_dir(base, now):
        cur_date = time.strftime("%Y-%m-%d", time.localtime(now))
        if base == "-":
            return base
        parts = os.path.split(os.path.normpath(base))
        if len(parts[1]) == 10 and parts[1].count("-") == 2:
            d = os.path.join(parts[0], cur_date)
        else:
            d = os.path.join(base, cur_date)
        os.makedirs(d, exist_ok=True)
        return d

    def remux_worker(raw, codec, ch, real_fps=0.0, end_ts=0.0):
        try:
            if not os.path.exists(raw) or os.path.getsize(raw) <= 1024:
                try:
                    os.remove(raw)
                except Exception:
                    pass
                return
            dst = raw.rsplit(".", 1)[0] + ".mkv"
            in_fmt = "h264" if codec == 4 else "hevc"
            import shutil
            tmp_dst = dst + ".tmp.mkv"
            ff_cmd = [args.ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-fflags", "+genpts"]
            if 5.0 <= real_fps <= 30.0:
                ff_cmd += ["-r", "%.3f" % real_fps]
            ff_cmd += ["-f", in_fmt, "-i", raw, "-c", "copy", tmp_dst]
            subprocess.run(ff_cmd, timeout=120)
            if os.path.exists(tmp_dst) and os.path.getsize(tmp_dst) > 1024:
                shutil.move(tmp_dst, dst)
                if end_ts > 0:
                    try:
                        os.utime(dst, (end_ts, end_ts))
                    except Exception:
                        pass
                os.remove(raw)
                print("[seg] ch%d %s (%d 字节, %s, %.2ffps)" % (ch + 1, os.path.basename(dst),
                                                               os.path.getsize(dst), in_fmt,
                                                               real_fps if real_fps > 0 else 0.0),
                      file=sys.stderr, flush=True)
            else:
                if os.path.exists(tmp_dst):
                    os.remove(tmp_dst)
        except Exception as e:
            print("[seg] ch%d 转封装失败: %s" % (ch + 1, e), file=sys.stderr, flush=True)

    def get_seg_state(ch):
        st = segs.get(ch)
        if st is None:
            st = {"n": 0, "t0": time.time(), "fh": None, "path": None, "codec": None, "date": "", "frames": 0}
            segs[ch] = st
            seg_locks[ch] = threading.Lock()
        return st, seg_locks[ch]

    def seg_open(ch, st, now):
        base = get_base_for_ch(ch)
        d = get_seg_dir(base, now)
        ts = time.strftime("%Y%m%d_%H%M%S", time.localtime(now))
        ext = "264" if st.get("codec") == 4 else "265"
        st["path"] = os.path.join(d, "%s_ch%d_%d.%s" % (ts, ch + 1, st["n"], ext))
        st["fh"] = open(st["path"], "wb")
        st["n"] += 1
        st["t0"] = now
        st["frames"] = 0
        st["date"] = time.strftime("%Y-%m-%d", time.localtime(now))

    def seg_roll(ch, st, now, reopen=True):
        """关闭当前分片并后台异步转封装（按实测帧率写入精准 PTS，避免默认 25fps 加速缩短时长）。"""
        if st["fh"]:
            try:
                st["fh"].close()
            except Exception:
                pass
            raw = st["path"]
            codec = st.get("codec")
            elapsed = max(1.0, now - float(st.get("t0") or now))
            frames = int(st.get("frames") or 0)
            real_fps = 0.0
            if frames >= 30 and elapsed >= 3.0:
                real_fps = max(5.0, min(30.0, frames / elapsed))
            st["fh"] = None
            st["frames"] = 0
            t = threading.Thread(target=remux_worker, args=(raw, codec, ch, real_fps, now), daemon=False)
            t.start()
            with remux_threads_lock:
                remux_threads[:] = [x for x in remux_threads if x.is_alive()]
                remux_threads.append(t)
        if reopen and args.segment > 0:
            seg_open(ch, st, now)

    out = sys.stdout.buffer if args.out == "-" else None
    n = 0

    record_all = (int(args.channel) == 0 and args.segment > 0)
    want = max(1, int(args.channel)) - 1   # 1 起 -> 0 起

    hub = None
    if args.hub_sock:
        try:
            hub = FrameHub(args.hub_sock)
            hub.start()
        except Exception as e:
            sys.stderr.write("[hub] 启动帧广播失败（不影响录像）: %s\n" % e)
            sys.stderr.flush()
            hub = None

    stop = {"v": False, "reason": "", "rc": 0}
    wstate = {"start_at": time.time(), "last_frame_at": 0.0, "got_frame": False}
    FIRST_FRAME_TIMEOUT = 35.0
    STALL_TIMEOUT = 45.0
    DISCONNECT_GRACE = 5.0

    def on_status(st):
        # st == 1 为底层 DISCONNECTED；宽限期后或已出帧后断开，立即触发退出交由 Go 看门狗重连
        if st == 1 and not stop["v"]:
            if wstate["got_frame"] or (time.time() - wstate["start_at"] >= DISCONNECT_GRACE):
                sys.stderr.write("[watchdog] 收到断线状态 [status] 1，退出以触发自动重连\n")
                sys.stderr.flush()
                stop["reason"] = "disconnected"
                stop["rc"] = 6
                stop["v"] = True

    cam._on_status_cb = on_status

    def on_frame(codec, channel, ts, data):
        nonlocal n
        now_f = time.time()
        wstate["last_frame_at"] = now_f
        wstate["got_frame"] = True
        # 无论单通道还是全通道录像，先把实时帧非阻塞广播给本机预览/抓拍订阅者
        if hub is not None:
            hub.publish(codec, channel, data, getattr(cam, "_last_frame_type", 0))
        # 非全通道模式只输出请求的镜头
        if not record_all and channel != want:
            return
        n += 1
        if n <= 6 or n % 100 == 0:
            sys.stderr.write("[frame] #%d codec=%d ch=%d len=%d ts=%d\n"
                             % (n, codec, channel, len(data), ts))
            sys.stderr.flush()
        # 输出原始 H264/H265 码流（Annex-B）
        if args.segment > 0:
            st, lock = get_seg_state(channel)
            with lock:
                now = time.time()
                cur_date = time.strftime("%Y-%m-%d", time.localtime(now))
                if st["fh"] is None:
                    st["codec"] = codec
                    seg_open(channel, st, now)
                elif st.get("codec") is None:
                    st["codec"] = codec
                try:
                    st["fh"].write(data)
                    st["frames"] = int(st.get("frames") or 0) + 1
                except Exception:
                    pass
                # 到分片时长或跨零点自动切分
                if (now - st["t0"] >= args.segment) or (st.get("date") and st["date"] != cur_date):
                    seg_roll(channel, st, now, reopen=True)
        elif out is not None:
            out.write(data)
        return

    cam._on_frame = on_frame

    def handler(sig, frm):
        stop["reason"] = "signal"
        stop["rc"] = 0
        stop["v"] = True
    signal.signal(signal.SIGTERM, handler)
    signal.signal(signal.SIGINT, handler)

    try:
        t0 = time.time()
        while not stop["v"]:
            time.sleep(0.5)
            now_w = time.time()
            if args.segment <= 0 and now_w - t0 >= 30:
                break
            if args.segment > 0:
                if wstate["got_frame"]:
                    idle = now_w - wstate["last_frame_at"]
                    if idle >= STALL_TIMEOUT:
                        sys.stderr.write("[watchdog] 连续 %.0f 秒未收到视频帧，判定断流退出重连\n" % idle)
                        sys.stderr.flush()
                        stop["reason"] = "frame_stall"
                        stop["rc"] = 6
                        break
                else:
                    waited = now_w - wstate["start_at"]
                    if waited >= FIRST_FRAME_TIMEOUT:
                        sys.stderr.write("[watchdog] 启动 %.0f 秒仍未收到首帧，退出重连\n" % waited)
                        sys.stderr.flush()
                        stop["reason"] = "first_frame_timeout"
                        stop["rc"] = 6
                        break
    finally:
        # 1. 先立即关闭并清理本机 FrameHub，防止预览/抓图误连死 Socket
        if hub is not None:
            hub.stop()
        # 2. 立即刷盘并转封装当前录像分片，保全断网前已录制画面
        if args.segment > 0:
            now = time.time()
            for ch, st in list(segs.items()):
                with seg_locks[ch]:
                    seg_roll(ch, st, now, reopen=False)
            with remux_threads_lock:
                pending = list(remux_threads)
            for t in pending:
                t.join(timeout=30)
        # 3. 带 5 秒超时释放 C 闭源库，防止断网瞬间 miot_camera_stop/free 死锁导致进程假活
        release_done = threading.Event()
        def _release_c():
            try:
                cam.stop()
                cam.free()
            except Exception:
                pass
            finally:
                release_done.set()
        rt = threading.Thread(target=_release_c, daemon=True)
        rt.start()
        if not release_done.wait(timeout=5.0):
            sys.stderr.write("[watchdog] C 库释放超时(5s)，强制退出以触发重连\n")
            sys.stderr.flush()
            os._exit(stop["rc"] or 6)
    sys.stderr.write("[done] 累计 %d 帧 (reason=%s)\n" % (n, stop["reason"] or "normal"))
    sys.stderr.flush()
    return stop["rc"]


if __name__ == "__main__":
    sys.exit(main())
