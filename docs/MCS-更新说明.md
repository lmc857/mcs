# MCS 更新说明

> 当前版本：**0.16.6**
> 更新日期：2026-12-01
> 适用：Windows 服务版、Linux 手动部署、源码部署

本文记录近期已交付的功能、升级注意事项和当前边界。详细操作见
[用户使用手册](MCS-用户使用手册.pdf)、[部署与运维手册](MCS-使用手册.md)、
[API 参考](MCS-API参考.md) 和 [架构说明](MCS-架构说明.md)。

## 未发布：控制台视觉改版 + 深色模式 + 智能助手

### 控制台界面

- 整体视觉升级：靛蓝渐变顶栏、大圆角卡片、彩色渐变图标块、胶囊按钮，画布改为浅紫灰；
- 导航改为顶栏横向菜单：业务（总览/报警/通话与对讲/广播/会议）+「配置」下拉，
  删除左侧栏与独立标题栏，页面标题收进内容区首行；
- 顶栏右侧保留实时时钟、主题切换、当前用户与角色；表格改成更紧凑的表头与行悬停；
- 报警横幅改为底部渐变红色浮层；
- 顶栏账号与退出合并为一个账号下拉（用户与密码 / 系统信息 / 退出登录），右侧按钮从 5 个减到 3 个；
- 登录页重做：左侧为动态渐变 + 通信拓扑动效（终端 → 服务器），右侧独立登录卡片；
  新增记住密码（仅存本机浏览器）、密码可见切换、回车登录、登录中状态与大写锁定提示；
- 移动端（≤1000px）自动切为顶部导航下拉 + 单列卡片，助手面板全屏。

### 深色模式

- 顶栏右侧三档切换：浅色 / 深色 / 跟随系统，选择存 `localStorage`，刷新不闪烁；
- 全部颜色走 CSS 变量（`--surface`/`--text`/`--line`/语义色/阴影/渐变），登录页、弹窗、表格、日志、助手面板都在两套主题下验证过；
- 跟随系统时会监听 `prefers-color-scheme` 实时切换。

### 智能助手

- 右侧浮标「智能助手」是唯一入口，面板吸附在窗口右下角（不再居中弹窗、不再有遮罩），
  可拖动左上角手柄调整大小并记忆尺寸；左侧历史会话（本地保存，可搜索/删除），右侧对话区；
- 未配置 API Key 时为**规则模式**：基于实时运行数据回答设备在线、待处置报警、活动通话、广播/寻呼、会议、日志排障等问题，并给出可点击的跳转按钮；
- 配置 OpenAI 兼容 API 后进入 **LLM 模式**：SSE 流式回答，支持 Markdown、复制、停止生成；
- 面板右上齿轮 → 助手设置：启用开关、服务商预设（DeepSeek/OpenAI/千问/Kimi/智谱/本地 Ollama）、Base URL、模型、API Key、温度、最大长度、系统提示词、测试连接、清除密钥；
- 后端接口见 [智能助手](MCS-智能助手.md)；密钥只存服务器 SQLite，接口只返回 `has_api_key`。

## 0.16.6：SIP 信令抓包

- 在 sipgo 传输层增加 SIP 消息 hook，抓取所有入站/出站 SIP 请求和响应；
- 覆盖事务层自动生成的 100/487 等响应；
- UDP SIP 使用 UDP pcap；TCP/TLS SIP 使用 TCP pcap；TLS 记录解密后的文本；
- 与 0.16.5 的 RTP/RTCP 抓包共用同一个 pcap 文件；
- Wireshark 对 TCP/TLS 的 5061 端口可使用 Decode As → SIP。

## 0.16.5：服务器媒体抓包

- 新增应用层 RTP/RTCP pcap 抓包，不需要 root；
- 控制台“系统信息”增加“网络抓包”面板：设置时长/大小、开始/停止、下载；
- 新增 API：
  - `POST /api/v1/capture/start`
  - `POST /api/v1/capture/stop`
  - `GET /api/v1/capture`
  - `GET /api/v1/capture/files/{name}`
- 抓包覆盖呼叫 relay 的 RTP/RTCP 双向收发，SRTP 场景记录解密后的明文包。

## 0.16.4：SIP/RFC 合规修复与视频 relay 缓冲

本次为稳定性和媒体诊断补丁版本。

### SIP / RFC

- 修复 CANCEL 未传播到 B 腿、B 腿 200 后本地校验失败仍向主叫返回空 200；
- REGISTER 绑定/expires、Digest qop/nc/replay、re-INVITE、BYE/ACK 对话标签校验；
- SDP：IPv6/多 m=/PT 64–95 拒绝、`a=rtcp` 独立端口、`o=` 版本、`m=audio 0` 保留；
- SRTP：crypto 套件选择、重放保护、answer tag、会议/寻呼/广播策略；
- 新增晚 offer（offerless INVITE）支持；
- 引入 sipgo v1.7.3 本地 fork，修复 CANCEL 200 To-tag 和 CANCEL 空 response panic。

### 媒体

- relay RTP/RTCP socket 收发缓冲提升到 4 MB，降低 H.264 关键帧突发时的发送背压；
- 新增 `video rtp stats` 与 relay 发送错误计数，便于定位丢包方向；
- 已确认 MCS 视频 relay 输出侧 `a_rx == b_tx`；设备→MCS 入包丢包仍需网络侧排查。

### 升级

- 覆盖二进制后重启服务；配置和数据库 schema 不需要迁移。

## 0.16.3：自动补全 RTCP 地址

- 如果原始 SDP 没有 `a=rtcp`，改写后的媒体段会自动补：
  - `a=rtcp:<MCS relay 端口> IN IP4 <MCS 地址>`
- 有 `a=rtcp-mux` 时不补，避免冲突；
- 有 `a=rtcp` 时继续改写 IP 和端口；
- 确保对端不会按默认 RTP+1 把 RTCP 发到 MCS 未监听的端口；
- 音频/视频媒体段分别使用自己的 relay 端口。

## 0.16.2：SDP RTCP 端口修复

- 0.16.1 只替换了 `a=rtcp` 的 IP，端口仍可能是对端的 4019；
- 现在 RTCP 端口同时改写为 MCS relay 实际端口；
- 支持：
  - `a=rtcp:4019 IN IP4 198.18.0.1`
  - `a=rtcp:4019`
- 避免 RTCP 发到 MCS 未监听的旧端口；
- 回归测试同时检查 origin、c=、RTCP IP 和 RTCP 端口。

## 0.16.1：SDP origin/RTCP 地址修复

- `rewriteSDPWithCrypto` 现在同时替换：
  - `o=` origin 的 IP；
  - `c=` 连接地址；
  - `a=rtcp:<port> IN IP4 <address>` 的 RTCP 地址；
- 不再向对端发送 `198.18.0.0/15` 等 VPN fake-IP；
- 修复 RTCP 被设备发往 fake-IP 导致 RTCP 丢失、NACK/PLI 和音视频同步异常；
- 新增 origin/RTCP 地址回归测试。

## 0.16.0：SDP 媒体属性顺序修复

- 修复 `rewriteSDPWithCrypto` 把 `a=crypto` 插在 `m=` 后的问题；
- 媒体段现在保持：
  - `m=`
  - `i=`
  - `c=`
  - `b=`
  - `k=`
  - `a=`
- `a=crypto` 插入在固定字段之后、原有 `a=` 之前；
- 音频和视频媒体段都修复；
- 新增 SDP 顺序自动化测试；
- 对 strict SDP 解析的终端可消除因顺序导致的解析失败/488。

## 0.15.1：B 腿准备阶段失败诊断

- B 腿在发出 INVITE 前失败时，不再留下空的 `b_leg_code=0 b_leg_error=`；
- 新增 `b-leg prepare failed` 日志，记录失败阶段：
  - rtp-relay
  - recorder
  - srtp-key
  - sdp-rewrite
  - contact-uri
- `call rejected` 的 `b_leg_error` 会包含具体阶段和错误；
- 用于定位“1005 没有收到 INVITE”这类 MCS 本地准备失败。

## 0.15.0：TLS 会话 Contact 合规与 B 腿状态落库

- B 腿 INVITE 的 Contact 跟随本腿实际传输：
  - TLS/sips：`<sips:mcs@host:tls_port;transport=tls>`
  - UDP：`<sip:mcs@host:udp_port;transport=udp>`
  - TCP：`<sip:mcs@host:tcp_port;transport=tcp>`
- 主叫侧 180/200/4xx/487 响应使用与主叫传输一致的 Contact；
- 广播 INVITE、OPTIONS 心跳同样按目标终端传输生成 Contact；
- 会议室/寻呼网页加入的 200 OK 也使用正确 Contact；
- Contact 端口使用实际监听端口，不再固定 `advertise` 的 5060；
- CDR 新增 `b_leg_code`、`b_leg_reason`，话单列表显示 B 腿失败码；
- 保留 B 腿真实 SIP 状态，不再全部合成 480。

## 0.14.4：保留 B 腿真实失败原因

- `tryTarget` 保存 B 腿最终 SIP 状态码/原因；
- 主叫收到的不再统一是 480；
- 486、488、603、404、5xx 等按实际结果返回；
- 401/407 仍转换为 480，避免把 MCS 到被叫的认证问题暴露成主叫认证问题；
- `call rejected` 日志新增 `b_leg_code`、`b_leg_reason`、`b_leg_error`；
- TLS/网络错误会保留在 `b_leg_error`，便于区分“SIP 拒绝”和“TLS 连不上”。

## 0.14.3：实时日志复制与排版

- 实时日志新增“复制当前日志”；
- 每行新增“复制”按钮；
- 下载改为下载当前筛选结果；
- 日志属性按字段名排序；
- 多行/控制字符归一化为一行，避免出现多行只有一个字符的异常排版；
- 日志布局改为消息在上、属性在下，便于阅读；
- 用户滚动查看历史时不会被自动刷新强制拉到底部。

## 0.14.2：SIP 认证排查

- `register auth failed` 日志新增认证诊断字段：
  - `auth_user`
  - `auth_realm`
  - `auth_uri`
  - `request_uri`
  - `auth_algorithm`
  - `auth_qop`
  - `expected_realm`
- 系统设置新增“SIP 认证 Realm”，默认 `mcs`；
- 话机认证 Realm 与 MCS 不一致时，可直接在网页修改并对齐；
- 文档补充注册认证失败排查。

## 0.14.1：版本号显示

- 顶栏新增 `MCS · 版本号`；
- 侧边栏底部显示版本；
- 登录框显示版本；
- 总览/系统信息版本改为统一读取 `/api/v1/system/info`；
- `/api/v1/healthz` 返回版本，登录前也能显示；
- 修复本地构建未注入版本时只显示默认开发版本的问题。

## 0.14.0：监听能力、证书上传与重启提示

- 新增 SIP over TCP 监听 `sip_tcp`（可选，留空关闭）；
- 系统设置顶部新增“当前监听与能力”表：
  - SIP UDP/TCP/TLS；
  - HTTP/HTTPS；
  - RTP/RTCP 动态 UDP；
  - SRTP 模式；
  - STUN/TURN/公网 IP；
- 证书支持网页直接上传：
  - SIP TLS 证书/私钥；
  - HTTPS 证书/私钥；
  - 终端 CA；
- 证书路径默认提示按当前操作系统和数据目录生成，不再固定显示 Windows 路径；
- 保存有变化时页面顶部显示“必须重启服务器后才生效”，可立即重启或稍后；
- 配置版本升级到 `settings_version=4`，兼容旧设置和 TCP 字段。

## 0.13.1：设备密码编辑

- 设备列表新增“编辑”按钮；
- 可修改名称、区域、SIP 密码、抓拍 URL；
- 密码留空不改；
- 修改密码后 MCS 注销该设备当前注册，旧密码立即失效；
- 设备需用新密码重新注册，话机上的密码也要同步修改。

## 1. 0.13.0：WebRTC ICE / STUN / TURN

### 1.1 ICE 配置

- WebRTC 支持配置外部 STUN/TURN；
- 配置同时应用于 Pion 服务端和浏览器；
- 新增网页“系统设置”字段：STUN 地址、TURN 地址、TURN 用户名/密码、WebRTC 公网 IP；
- 新增 `GET /api/v1/webrtc/config`，把 ICE 配置下发给已登录浏览器；
- Pion `SetNAT1To1IPs` 支持服务器在 NAT 后发布公网 host candidate。

### 1.2 部署方式

STUN/TURN 使用标准服务，不需要 MCS 单独开发：

- STUN 可用公共 STUN 或 coturn；
- TURN 推荐 coturn，需要公网 IP、3478 UDP/TCP、中继端口范围；
- MCS 不内置 TURN 服务，只作为 ICE 客户端；
- 浏览器和 MCS 都需要能访问 TURN。

### 1.3 限制

- SIP 话机侧仍不支持 ICE/STUN/TURN；
- 未配置 TURN 时跨公网仍可能失败；
- TURN 密码会下发给登录后的浏览器，建议使用专用账号；
- 内置 TURN 服务未实现。

## 2. 0.12.0：激活码一机一码

### 2.1 机器绑定

- MCS 启动时生成本机机器码，显示在“配置 → 授权管理”；
- 机器码由系统唯一标识（Windows MachineGuid/BIOS/系统盘序列，Linux machine-id/DMI UUID，macOS IOPlatformUUID）做 SHA-256 后生成；
- 原始硬件标识不上传，只显示摘要；
- 激活码必须包含机器码，激活时与本机机器码比对；
- 机器码不一致直接拒绝；
- 旧版未绑定机器的通用激活码不再可用。

### 2.2 签发工具

`mcs-license` 新增必填参数：

```bash
-machine "MCS-C6IR-UGIW-XQ6S-TR7V-7FBQ-562V-QU"
```

客户流程：

1. 授权页复制本机机器码；
2. 把机器码、客户名称、话机数量发给供应商；
3. 供应商生成绑定码；
4. 客户粘贴激活。

### 2.3 升级兼容

0.11.0 及以前的激活码没有机器字段，升级到 0.12.0 后会被拒绝：

```text
该激活码是旧版通用授权，未绑定设备；请使用本机机器码重新签发
```

已有设备、授权到期时间等数据不会丢失；需要重新签发并激活。

### 2.4 更换硬件

重装系统、更换系统盘、虚拟机克隆/迁移、Windows sysprep 等可能导致机器码变化。机器码变化后需要按新机器码重新签发。

## 3. 0.11.0：SIP TLS 全链路与网页 TLS/SRTP 配置


### 3.1 SIP TLS

- 支持 SIP over TLS 入站监听，最低 TLS 1.2；
- **支持 MCS 出站 B 腿使用 TLS**；
- 保留终端 Contact 中的 `transport=tls`；
- 保存 REGISTER 时记录的传输方式，Contact 缺少 transport 时自动补齐；
- 报警呼叫、广播 INVITE、心跳 OPTIONS 均按终端注册传输方式出站；
- 新增 `tls_ca`，用于信任终端自签证书/私有 CA；
- 新增 `tls_insecure`，仅用于内网自签证书测试；
- 证书和私钥在网页保存时做匹配校验。

### 3.2 HTTPS 控制台

- HTTPS 监听和证书可网页配置；
- HTTPS 证书为空时复用 SIP TLS 证书；
- HTTPS 下控制台 Cookie 自动带 `Secure`。

### 3.3 SRTP 策略

新增 `srtp_mode`：

| 值 | 行为 |
| --- | --- |
| `auto` | 默认；终端协商 SAVP 就使用 SRTP，普通 RTP 也可用 |
| `required` | 点对点/报警呼叫必须使用 SDES-SRTP |
| `off` | 拒绝 SRTP，只允许普通 RTP |

仍只支持：

- SDES-SRTP；
- `AES_CM_128_HMAC_SHA1_80`；
- `AES_CM_128_HMAC_SHA1_32`；
- 音频/视频/SRTCP；
- 两腿独立密钥。

### 3.4 网页配置

位置：

```text
配置 → 系统设置 → 服务器设置
```

可配置：

- SIP TLS 监听；
- TLS 证书/私钥；
- 终端 CA；
- 跳过终端证书校验；
- HTTPS 监听；
- HTTPS 证书/私钥；
- SRTP 模式。

保存后重启生效，不需要直接修改 `config.yaml`。

### 3.5 配置兼容

- 旧版 `server_settings` 没有 TLS 字段，升级时会保留 `config.yaml` 中已有的 TLS 配置；
- 新保存的设置带 `settings_version=2`；
- 旧版没有 `srtp_mode` 时默认为 `auto`。

## 4. 0.10.0：广播分区网页管理、Windows 重启修复

### 4.1 网页广播分区

位置：

```text
业务 → 广播 → 广播分区管理
```

支持新增/修改/删除：

- 分区 ID、名称、寻呼短号；
- PCMU/Opus；
- 单播/组播；
- 组播地址端口；
- 成员分机。

配置保存到 SQLite，立即生效，重启保留。分区正在广播时禁止修改/删除。

### 4.2 Windows 网页重启

- 安装脚本增加 `sc failureflag MCS 1`；
- `-service` 模式退出前启动辅助进程，等待后执行 `sc.exe start MCS`；
- 解决部分环境开启心跳后网页重启不恢复的问题；
- 已有安装建议运行 `Repair-Service.cmd` 更新服务恢复策略。

### 4.3 会议视频发言人选择

- 不再因为静音包/舒适噪声/DTX 抢占视频；
- 按音频 RMS 能量选择发言人；
- 新发言人持续约 900ms 才接管画面；
- 静音参会者不能成为当前视频源；
- 减少画面跳到错误人员和闪烁。

### 4.4 视频查看噪音

- 网页“视频”改为纯查看，不打开浏览器麦克风；
- 只有门口机通话显示“视频对讲”，才启用麦克风；
- 服务端不再把非门口机通话的浏览器麦克风转发给 A 腿；
- 修复 1002 呼叫 8000、1003 接听后，网页看视频导致 1002 听到环境噪音的问题。

## 5. 0.9.x：授权与视频修复

### 5.1 离线授权

- Ed25519 签名激活码；
- 离线激活，不依赖授权服务器；
- 试用 4 台话机；
- 授权话机总数/并发在线限制；
- 网页“授权管理”；
- 私钥签发工具 `mcs-license`。

### 5.2 授权到期

- 激活码支持 `expires_at`；
- 网页显示到期时间/剩余天数；
- 到期后自动回落到试用授权；
- 已在线话机不强制下线；
- 新增按到期时间签发的命令参数。

### 5.3 会议视频与网页音频

- 会议视频按当前发言人切换；
- 修复网页视频查看注入浏览器麦克风导致的噪音；
- 区分“视频”和“视频对讲”。

## 6. 升级前准备

1. 备份：

```text
data/mcs.db
data/recordings/
config.yaml
.license/ 或备份的授权私钥
```

2. 记录当前版本和 Windows 服务安装方式；
3. 确认 `advertise` 使用设备可达 IP；
4. 如果启用 TLS/SRTP，准备 PEM 证书和私钥；
5. 在测试机先验证：

- 注册；
- 呼叫；
- 报警；
- 广播/寻呼；
- 视频；
- TLS/SRTP。

## 7. Windows 升级

使用新安装包或替换 `mcs.exe` 后：

```powershell
Restart-Service MCS
```

如果网页重启异常，运行安装目录下的：

```text
Repair-Service.cmd
```

0.10.0 起服务恢复策略应包含：

```powershell
sc.exe failureflag MCS 1
```

## 8. Linux 升级

```bash
systemctl stop mcs
# 备份旧二进制
cp mcs mcs.bak
# 替换新二进制和网页资源
systemctl start mcs
```

如果使用 HTTPS/TLS，确认证书路径对运行用户可读。

## 9. 升级后验证清单

- [ ] 控制台登录正常；
- [ ] 设备注册在线；
- [ ] 点对点呼叫双向音频；
- [ ] 报警 8000 呼叫和升级；
- [ ] 网页视频查看；
- [ ] 门口机“视频对讲”；
- [ ] 广播单播/组播；
- [ ] 实时寻呼；
- [ ] 会议音频/视频；
- [ ] SIP TLS 端口可连接；
- [ ] HTTPS 控制台可访问；
- [ ] SRTP 通话 SDP 为 `RTP/SAVP`；
- [ ] 重启后授权、分区、TLS 配置保留。

## 10. 当前边界

- SIP 终端只支持 SDES-SRTP，不支持 DTLS-SRTP；
- 不支持 mTLS/客户端证书认证；
- 广播、寻呼、会议仍使用明文 RTP；
- 网页配置证书填写服务器文件路径，暂不支持网页上传证书文件；
- 组播代码已实现，真实交换机和音箱仍需现场验证；
- 报警视频仍是单路当前发言人，不是多画面 MCU；
- Windows 网页重启依赖服务管理器/辅助进程，手动运行 `mcs.exe` 不会自动重启；
- STUN/TURN 使用外部标准服务，不内置 TURN；SIP 侧不支持 ICE。

## 11. 版本与交付物

| 版本 | 主要内容 |
| --- | --- |
| 0.16.3 | SDP 缺失 a=rtcp 时自动补全 MCS relay 端口 |
| 0.16.2 | SDP RTCP 端口改写为 MCS relay 端口 |
| 0.16.1 | SDP origin/RTCP 地址修复，去除 VPN fake-IP |
| 0.16.0 | SDP 媒体属性顺序修复（m/i/c/b/k/a） |
| 0.15.1 | B 腿准备阶段失败日志（Contact/SDP/SRTP/relay） |
| 0.15.0 | TLS Contact sips 修复、A/B/广播/心跳 Contact、CDR B 腿码 |
| 0.14.4 | B 腿真实失败码/原因透传与日志 |
| 0.14.3 | 实时日志复制、布局、筛选下载 |
| 0.14.2 | SIP 认证日志、认证 Realm 网页配置 |
| 0.14.1 | 版本号顶栏/侧边栏/登录框显示 |
| 0.14.0 | SIP TCP、能力面板、证书上传、跨平台路径、重启提示 |
| 0.13.1 | 设备编辑与 SIP 密码修改，改密强制重新注册 |
| 0.13.0 | WebRTC ICE、STUN/TURN 网页配置、浏览器 ICE 配置 |
| 0.12.0 | 激活码一机一码、机器码绑定、换机需重签 |
| 0.11.0 | SIP TLS 出站、网页 TLS/HTTPS/SRTP 配置、SRTP 策略 |
| 0.10.0 | 网页广播分区、Windows 重启修复、会议发言人/视频噪音修复 |
| 0.9.3 | 视频查看不注入麦克风，区分视频对讲 |
| 0.9.2 | 会议视频按发言人切换 |
| 0.9.1 | 授权到期时间 |
| 0.9.0 | 离线授权与话机数量限制 |

Windows 0.14.0 包：

```text
dist/MCS-Windows-Build-0.14.0.zip
SHA-256: d53c2035bd2f4021a6bc5a264100b3ad682504a69c6fdfde52556bf1fc89d2dc
```

> 安装包和二进制属于构建产物，不在 Git 仓库中；源码提交以仓库 `main` 分支为准。
