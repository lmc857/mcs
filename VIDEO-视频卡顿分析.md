# MCS 视频通话卡顿分析（2026-11-28）

## 现象

- 设备（1005）经 MCS 呼叫 Linphone（1010），视频大约 1~2 秒才刷新一帧。
- 换另一个话机经 MCS 仍然卡顿。
- 设备与话机直连 IP 通话正常。

## 证据

### Linphone

同一次通话 Linphone 两个 RTP 流的统计：

```text
音频: 收到 1818 包, 累计丢失 247 包
视频: 收到  995 包, 累计丢失 126 包
```

两个流都约有 11~12% 丢包，视频表现最明显。日志反复出现：

```text
Incomplete H264 frame (missing marker bit ...)
H26xDecoder: corrupted frame
```

音频主观正常（丢包被 PLC 掩盖），但视频丢包会直接导致 H264 参考帧损坏。

### MCS

当前通话：

```text
call video: a_pt=97 b_pt=97 transcode=false
```

说明不是 codec/PT/转码问题。

活动通话期间 MCS UDP relay socket 统计（约 13 秒）：

| 方向 | relay socket | 收字节 | 发字节 |
|---|---|---:|---:|
| A 侧视频 | 55256 | 305,398 | 720（仅 RTCP） |
| B 侧视频 | 51247 | 2,592（RTCP） | 145,963 |

即 A 侧视频 relay 已收到约 305 KB，但 B 侧只发出约 146 KB；转发过程中出现明显积压/丢包。

MCS 的所有 relay socket 默认：

```text
rhiwat = 786,896
shiwat =   9,216
```

`shiwat` 只有 **9 KB**，而 H264 关键帧是突发大包流，容易把 UDP 发送缓冲填满。

## 根因判断

MCS 视频 relay 的 UDP **发送缓冲过小（9 KB）**：

1. 设备发送 H264 关键帧时，包会成串到达。
2. MCS relay 逐包 `WriteToUDP`；B 侧发送缓冲很快被填满，写操作阻塞。
3. relay 的单一读循环被阻塞，A→MCS 方向 UDP 接收缓冲开始溢出，丢视频包（音频包小且速率低，主观上不明显）。
4. 丢包后 H264 P 帧损坏，Linphone 只能显示下一个 IDR 关键帧，表现就是 1~2 秒一帧。
5. 直连 IP 不经过 MCS relay，没有这个 9 KB 发送缓冲和额外转发循环，所以不卡。

## 已做的代码修复

`internal/sipserver/media.go`：

- 新建 relay 时同时设置 RTP/RTCP socket 的收发缓冲为 **4 MB**：

```go
_ = c.SetReadBuffer(4 << 20)
_ = c.SetWriteBuffer(4 << 20)
```

`internal/sipserver/call.go`：

- `finish` 增加 `video rtp stats` 日志；
- relay 发送失败计数 `txErr`，便于确认是否仍有发送错误。

已构建新二进制（未替换运行中的进程）：

```text
bin/mcs-fix
```

## 验证方式

重启 MCS 到 `bin/mcs-fix` 后：

1. 再打一通同场景视频电话。
2. 查看 MCS `netstat -anv -p udp`，relay socket 的 `shiwat` 应接近 4 MB。
3. MCS 日志应出现 `video rtp stats`，且 `a_rx`/`b_tx` 接近；
4. Linphone 日志的视频 `incoming cumulative lost` 应显著下降，`H26xDecoder: corrupted frame` 应基本消失。

> 当前运行中的 MCS 仍是旧二进制（PID 20943），本文件对应代码修复**尚未重启生效**。

## 重启后复测（2026-11-28 10:27）

重启到带修复的新二进制后的一通 68 秒视频通话：

```text
video rtp stats:
  a_rx=1613  b_tx=1613  a_err=0  b_err=0
  b_rx=135   a_tx=135
```

同一通话 Linphone 统计：

```text
音频: 收到 3032, 累计丢失 321
视频: 收到 1613, 累计丢失 136
```

关键结论发生变化：

- MCS 视频 relay **收到的 1613 个包全部转发出去**（`a_rx == b_tx`），发送错误为 0。
- Linphone 也**收到了 1613 个包**，但它根据 RTP 序列号认为丢了 136 个。
- 音频同样 `a_rx == b_tx == 3032`，Linphone 报丢 321。

因此：

1. **MCS 的输出侧已经不再丢包**，4 MB 发送缓冲修复有效。
2. 序列缺口在 **MCS 应用层收到包之前**就已经存在，或者来自设备 RTP 序列本身。
3. 问题范围缩小到：**设备 → MCS 的 UDP 接收路径 / MCS 内核接收缓冲 / 设备发送端**，而不是 MCS→Linphone 的转发。
4. 需要抓设备到 MCS 的入包，确认设备实际发出的 RTP 包数与序列号。

## 入包 pcap 分析（2026-11-28 10:35）

抓到 `en13` 上的 1.5 MB pcap（此前 `en0` 抓错网卡，只有 24 字节）。

设备（192.168.68.79）→ MCS（192.168.68.106）的 RTP：

| 流 | 源端口→目的端口 | PT | 抓到的包数 | 序列号跨度 | 序列号缺口 |
|---|---|---:|---:|---:|---:|
| 音频 | 4032→64412 | 8 (PCMA) | 1284 | 1502 | **218** |
| 视频 | 4034→58194 | 97 (H264) | 996 | 1157 | **161** |

同一通话 MCS 日志 call 8：

```text
rtp stats:      a_rx=1284  b_tx=1284
video rtp stats: a_rx=996  b_tx=996  a_err=0  b_err=0
```

结论：

- pcap 中设备实际发到 MCS 网卡的音频/视频包数 = MCS `a_rx`
- MCS `a_rx` = MCS `b_tx`，输出侧没有丢包
- **序列号缺口已经在 pcap 里出现**，也就是丢包发生在 **设备 → MCS 的网络路径**，或者设备本身发出的 RTP 序列就有缺口
- MCS 不是丢包点；4 MB 缓冲修复没有解决这一点是合理的

下一步：抓一次 **设备直连 Linphone** 的同样 pcap（仍用 en13、同样 host 过滤），对比直连时是否也有序列缺口、以及码率是否更低。
