# MCS SIP/RFC 合规审查报告

- 审查对象：`mcs`（minisip_server）当前工作区；SIP 栈为 sipgo v1.7.3
- 审查时间：2026-11-27
- 范围：`internal/sipserver` 全部非测试代码，以及 `cmd/uasim`、`internal/store`、`internal/config` 中与 SIP 行为相关的部分
- 方法：6 个专项审查 agent + 2 个独立复核 agent；静态阅读 + sipgo/pion 源码核对 + 3 个临时复现测试 + `.run` 历史日志
- 约束：未修改生产代码；未重启/干扰 5060/5061/18080/18443 上的运行实例

**严重性口径**
- **P0**：核心呼叫控制直接失效、高频触发，必须立即修
- **P1**：条件触发但后果严重，或安全/媒体交付缺陷
- **P2**：RFC MUST/SHOULD 违反、边角互操作问题，排期修
- **P3**：规范清理/可维护性

> 结论：SIP 栈的基础事务重传、To-tag、rport、非 2xx ACK 等大量细节由 sipgo 正确处理，但应用层存在 **1 个 P0、7 个 P1、约 20 个 P2/P3** 问题。其中 3 个已用最小用例稳定复现：CANCEL 不取消 B 腿、B 腿 200 失败后主叫收到空 200、REGISTER 200 缺少绑定/expires。这三类最像测试中发现的“低级错误”。

> **修复进展（2026-11-28）**：全部 P0/P1/P2 清单项已处理；包括 405/Require/415、Digest 加固、re-INVITE、BYE/ACK tag、codec/录音、m=audio 0、SRTP 会议/寻呼拒绝与 crypto 选择/重放、会议/寻呼 PT 与方向、RTCP 独立 socket、SDP 版本/IPv6/多 m=、INFO/404/480、ACK 超时、data race、版本注入、广播首答即起播、487 To-tag、晚 offer，以及最后一项 CANCEL 200 To-tag（本地 sipgo fork + 补丁）。细节见第 7–16 节；无剩余阻塞项。

---

## 0. 优先级总览

| 编号 | 问题 | 严重性 | 状态 |
|---|---|---|---|
| P0-1 | 主叫 CANCEL 不取消 B 腿；B 腿继续振铃/应答，最坏永久挂起 | P0 | ✅ 已复现；✅ 已修复（首轮） |
| P1-1 | B 腿 200 后本地校验失败：主叫收到 **无 SDP 的 200 OK**，B 腿 200 不被 ACK、不 BYE | P1 | ✅ 已复现；✅ 已修复（首轮） |
| P1-2 | REGISTER 200 不枚举绑定、Contact 无 expires；Expires 优先级反；长租期回显导致 5 分钟后离线 | P1 | ✅ 已复现 + 日志；✅ 已修复（首轮） |
| P1-3 | Digest 不校验 uri、接受 qop 缺失、无 nc 重放保护：5 分钟内可重放 Authorization 劫持注册 | P1（安全） | 🔍 确认；✅ 已修复（第二批） |
| P1-4 | 对话内 re-INVITE 未识别：按 Contact 发回 404，按短号发会覆盖旧对话 | P1 | 🔍 确认；✅ 已修复（第二批） |
| P1-5 | BYE 仅按 Call-ID 匹配，不校验 tag；伪造 BYE 可拆通话；校验失败仍拆线且不回包 | P1（安全） | 🔍 确认；✅ 已修复（第二批） |
| P1-6 | 录音/转码用错编码（codecA 而非 B answer 选中的 codecB）；PT 101/13 被当 G.711 | P1（媒体） | 🔍 确认；✅ 已修复（第三批） |
| P1-7 | SDP `m=audio 0`（合法拒绝流）被改成可用中继端口；同类型多 m= 共用端口 | P1（媒体） | 🔍 确认；✅ 已修复（第三批，m=audio 0 部分） |
| P2-1 | 会议/寻呼/广播对 SAVP offer 回 RTP/AVP；`srtp_mode=required` 不生效 | P2（安全/合规） | 🔍 代码确认 |
| P2-2 | RTCP 端点模型：无 a=rtcp 时用 RTP 端口而非 RTP+1；忽略 a=rtcp 地址；同端口未声明 rtcp-mux | P2（媒体） | 🔍 代码确认 |
| P2-3 | 会议 answer 忽略协商 PT、拒绝视频时删除 m=video 行、方向恒 sendrecv | P2（会议） | 🔍 代码确认 |
| P2-4 | 广播 ACK 后 codec/地址校验失败不 BYE；5s 超时可拖到 32s；抢占时新 INVITE 早于旧 BYE | P2（条件 P1） | 🔍 代码确认 |
| P2-5 | SRTP 只取第一条 a=crypto；answer tag 恒 1；pion 默认关闭重放保护 | P2（SRTP） | 🔍 代码/库确认 |
| P2-6 | 405 无 Allow、Require 未 420、OPTIONS 缺头、415/晚 offer、ACK 超时不 BYE、487 To-tag、会议 BYE/ACK、o= 版本、IPv6/媒体级 c=、SDP 空行、isRTCP 误判、非法 Expires、Contact:*、404 vs 480、INFO 200、data race、头注入、版本串 | P2/P3 | 见第 3 节 |

---

## 1. P0/P1 详细分析

### P0-1 主叫 CANCEL 不会取消 B 腿，最坏导致通话永久挂起

**位置**
- 应用：[call.go:185-221](internal/sipserver/call.go#L185-L221)、[call.go:942-967](internal/sipserver/call.go#L942-L967)
- 库：[transaction_layer.go:154-184](.gomodcache/github.com/emiago/sipgo@v1.7.3/sip/transaction_layer.go#L154-L184)、[dialog_ua.go:61-68](.gomodcache/github.com/emiago/sipgo@v1.7.3/dialog_ua.go#L61-L68)

**违反**：RFC 3261 §9.2。CANCEL 应取消对应的 pending INVITE 事务；未匹配到 INVITE 事务时 SHOULD 回 481；原请求已有最终响应时 CANCEL 不应影响会话。

**根因**：sipgo 事务层在匹配到 INVITE 服务端事务时，自己回 `200 OK (CANCEL)` 并让 FSM 发 487，**不会调用 `srv.OnCancel(handleCancel)`**。`ReadInvite` 注册的 `tx.OnCancel` 只把 `DialogServerSession` 置为 Ended，应用没有监听它，所以：

```go
// call.go:185-199
ctx, cancel := context.WithCancel(context.Background())
c := &call{..., ctx: ctx, cancel: cancel}
...
c.calls.add(c)
...
s.bridge(c, offer)          // 同步阻塞，B 腿继续
```

`c.ctx` 不取消 → `tryTarget` 的 `dcs.WaitAnswer(ctx, ...)` 继续 → B 腿继续振铃。

两种后果：
- **常见路径（B 腿一直不应答）**：20–60 秒后 B 腿超时，CDR 记 `no_answer`（应为 `canceled`）；振铃期间主叫已收到 487，双方状态不一致。
- **最坏路径（B 腿随后应答）**：代码仍会 ACK B 腿并尝试向已经终止的 A 腿事务写 200；随后 `bridge` 停在 `<-c.ctx.Done()`，**永久阻塞**：B 腿已建立、A 腿已取消、无 BYE、无 CDR、registry 永久残留。

**复现**：临时测试 `TestReproCancelDoesNotReachBLeg` 使用真实 sipgo UAC/UAS 走 MCS：主叫收到 180 后 CANCEL；输出：

```
BUG: caller CANCEL did not reach the B-leg; callee keeps ringing
BUG: call still active after caller CANCEL: [{... State:ringing}]
```

**最小修复**
1. `ReadInvite` 之后把库的取消信号接到应用：
   ```go
   go func() { <-dss.Context().Done(); c.cancel() }()
   // 或 tx.OnCancel(func(*sip.Request){ c.cancel() })
   ```
2. `tryTarget` 在 `WaitAnswer` 返回成功后、向 A 发 200 之前检查 `c.ctx.Err()`；若已取消，`Ack` 后 `Bye` B 腿并 `finish("canceled")`。
3. `handleCancel` 只对“仍在振铃且确有匹配 INVITE 事务”的呼叫生效；已应答/找不到事务一律 481，且不能只 `finish` 而不给 B 发 BYE（见 P2-6 第 6 项）。

> 附带问题（库 bug，P2）：sipgo 的 487 由 `tx.origin`（无 To-tag 的原始请求）生成，而 100/180/200 使用 `ReadInvite` 预置的 tag，两者 tag 不一致，违反 RFC 3261 §8.2.6.2。应用侧没有干净修法，建议给 sipgo 提 issue/patch。

---

### P1-1 B 腿 200 后本地校验失败：主叫收到无 SDP 的 200 OK，B 腿 200 不被 ACK

**位置**：[call.go:468-478](internal/sipserver/call.go#L468-L478)、[call.go:543-626](internal/sipserver/call.go#L543-L626)、[call.go:307-326](internal/sipserver/call.go#L307-L326)

**违反**：RFC 3261 §13.2.2.4（UAC 必须 ACK 收到的每个 2xx；不接受应 ACK 后 BYE）；RFC 3264 §6（对带 offer 的 INVITE，2xx 必须含 answer）。

**根因**：`WaitAnswer` 的 `OnResponse` 把**所有**非 provisional 响应写入 `lastCode`，包括 200。随后一旦 SRTP/SDP/媒体准备失败，代码只 `cleanupAttempt()`（内部是 `b.Close()`，不发 ACK/BYE）并返回 false。`bridge` 在全部 target 失败后用 `lastCode=200, "OK"` 给主叫回 **body=nil 的 200 OK**：

```go
// call.go:307-326
if lastCode > 0 { code, reason = lastCode, lastReason }  // 200 OK
...
_ = c.a.Respond(code, reason, nil, c.aContactHeader())
```

**复现**：`TestReproBleg200ThenFailure` 让 B 腿回 200+SAVP（A 腿为明文 RTP），输出：

```
caller got 200 body=0 bytes (content-type=<nil>)
BUG: 200 OK forwarded to caller with no SDP answer
callee dialog state after failure = Established   // 200 未被 ACK
```

**触发条件**：B 腿 200 与 A 腿 SRTP 模式不一致、B 腿空 SDP/无 audio m= 行、crypto suite/key 非法、SDP 改写失败等。现场更常见的是异常终端或 SRTP 配置不一致，不是每次呼叫必现；一旦触发就是“主叫显示接通、实际无媒体、被叫僵尸会话”。

**最小修复**
1. `bridge` 只把 3xx–6xx 作为主叫最终响应；2xx 本地失败统一改回 480/488，`lastCode` 仍保留给 CDR。
2. `WaitAnswer` 成功后**立即 ACK**，再做 SDP/SRTP 校验；失败时 `Ack` + `Bye` B 腿，再给 A 回 488/480。
3. 增加 `infoB.HasAudio && infoB.AudioPort > 0` 检查；`m=audio 0` 不能当成功（见 P1-7）。

---

### P1-2 REGISTER 绑定/租期语义错误，真机 5 分钟后被误判离线

**位置**
- [server.go:266-271](internal/sipserver/server.go#L266-L271)（无 Contact 查询）
- [server.go:311-334](internal/sipserver/server.go#L311-L334)（200 回显）
- [server.go:375-394](internal/sipserver/server.go#L375-L394)（TTL 解析）
- [store.go:184-199](internal/store/store.go#L184-L199)（单绑定模型）

**违反**：RFC 3261 §10.3 第 7/8 步、§10.2.1.1、§10.2.2、§10.2.3。

三个独立缺陷：

1. **无 Contact 的 REGISTER 查询**：直接 `200 OK`，不返回当前绑定。RFC 要求 200 枚举全部 current bindings。
2. **刷新/注册的 200**：把请求第一个 Contact 原样回显，**不追加 `expires` 参数**，另加顶层 `Expires`。RFC 要求每个 Contact 带 registrar 实际选择的 expires；顶层 `Expires` 不能替代 Contact 的 `expires` 参数。
3. **Expires 与 Contact expires 的优先级反了**：代码先看 `Expires` 头，再看 Contact 的 `expires` 参数；RFC 3261 §10.3 第 7 步明确 Contact 的 expires **优先**。非法 Expires（如 `abc`、`-1`）还会被当成 0 直接注销。

**复现**：`TestReproRegisterResponseContact`：

```
200 Contact="<sip:1001@127.0.0.1:5099>" Expires="60"
BUG: Contact binding has no expires parameter
query 200 Contact=""
BUG: REGISTER query 200 OK has no current binding
```

**日志证据**（`.run/lan-overnight.log`）：
- 第 5657 行：1002 的 Contact 带 `expires=3704`，服务端只授予 `ttl=300`，200 会把 3704 原样回给终端。终端若相信 3704，5 分钟后服务端已判离线，呼入失败。
- 第 5649 行：1004 的 Contact 明确 `expires=0`（注销意图），服务端仍按 `ttl=300` 注册；这是“同时带 Expires/Contact expires”导致优先级错误的直接现场证据。

**最小修复**
- `registrationTTL` 先解析 Contact 的 `expires`（大小写不敏感），再回退 `Expires`，最后默认值；非法值 400，负值按 0 或 400。
- 200 一律用 store 中当前绑定生成 `Contact: <...>;expires=<实际剩余秒>`；查询也返回；多 Contact 需多绑定存储，不能静默截断。
- 识别 `Contact: *`：只有 `Expires: 0` 且只有一个 Contact 时执行注销，否则 400。

> 备注：严格说是 MUST 违反；现场多数终端能容忍，但它会造成“注册成功但 5 分钟后呼入失败”的隐性故障，建议按 P1 处理。

---

### P1-3 Digest 不校验 uri、接受 qop 降级、无重放保护

**位置**：[digest.go:84-109](internal/sipserver/digest.go#L84-L109)、[digest.go:112-166](internal/sipserver/digest.go#L112-L166)、[digest.go:33-63](internal/sipserver/digest.go#L33-L63)

**违反**：RFC 7616 §3.3/§3.4、RFC 2617 §3.2.2。`uri` 必须与实际 Request-URI 一致；挑战声明 `qop="auth"` 时，客户端必须按 qop 计算；`nc` 用于防重放。

具体：
- `Verify` 直接拿客户端给的 `uri` 参与摘要计算，**从不与 `req.Recipient` 比较**；客户端完全省略 uri 时才用 requestURI。
- `qop` 为空时走 RFC 2069 三元组分支并接受，等于允许客户端单方面降级。
- nonce 是无状态 HMAC+5 分钟时间窗，`nc` 从不检查，也没有 per-nonce 状态。

**影响**：SIP 默认 UDP 明文。同网段抓到一条 REGISTER 的 Authorization，在 5 分钟内原样重放，即可把该 AOR 重新注册到攻击者 Contact（注册劫持），或重放注销请求造成 DoS。没有发现“无需密码直接绕过”的路径，因此定 P1 而不是 P0。

**最小修复**
- `Verify` 比较规范化后的 `p["uri"]` 与 Request-URI，不一致 401。
- 强制 `qop=auth` 且 `nc` 为 8 位 hex、`cnonce` 非空；拒绝无 qop 的响应。
- 按 nonce 记录已用 `nc`（或滑动窗口），重复即 401；nonce 过期时回 401 且带 `stale=TRUE`（当前也缺）。
- 更根本：INVITE/BYE/CANCEL 目前完全无鉴权，建议至少对来自非信任网段的请求做源地址 ACL 或逐请求鉴权。

---

### P1-4 对话内 re-INVITE 未识别：404 / 覆盖旧对话

**位置**：[call.go:145-164](internal/sipserver/call.go#L145-L164)、[call.go:78-87](internal/sipserver/call.go#L78-L87)

**违反**：RFC 3261 §12.1、§12.2.2、§14.1。对话内请求必须按 Call-ID+本地/远端 tag 匹配对话。

`handleInvite` 用 Request-URI 的 user 路由。MCS 的 200 OK Contact 是 `sip:mcs@...`，所以终端发 re-INVITE（hold/unhold、session timer、视频重协商）时 `to="mcs"`，必然 404；若终端把 R-URI 发回短号，`ReadInvite` 会给 To 重新 `Add("tag", uuid)`（覆盖原 tag），`calls.add` 又用同一 A 腿 Call-ID 覆盖旧 call，旧 relay/录音/对话泄漏。

**最小修复**：INVITE 入口先按 Call-ID+to/from tag 查对话；命中则按 re-INVITE 处理。未实现重协商时回 488（或 501），**不要**进入 `ReadInvite`/`calls.add`。`calls` registry 应改为对话键，至少不能覆盖同 Call-ID 的旧 call。

> 触发依赖终端；门禁短呼叫通常不 re-INVITE，但 hold/视频/会话定时器会。建议 P1。

---

### P1-5 BYE 只按 Call-ID 匹配，可被伪造拆线

**位置**：[call.go:880-918](internal/sipserver/call.go#L880-L918)；库：[dialog_server.go:424-430](.gomodcache/github.com/emiago/sipgo@v1.7.3/dialog_server.go#L424-L430)、[dialog_client.go:24-39](.gomodcache/github.com/emiago/sipgo@v1.7.3/dialog_client.go#L24-L39)

**违反**：RFC 3261 §12.2.2、§15。

- `handleBye` 只用 Call-ID 查找 call。
- A 腿 `DialogServerSession.ReadBye` 只校验 `CSeq >= 初始 INVITE CSeq`，**不校验 Call-ID/From-tag/To-tag**；B 腿 `DialogClientSession.ReadBye` 连 CSeq 都不校验。
- 校验失败时只 `log.Warn`，然后**仍然** `hangup`，且不回任何响应（对端会重传到 32s）。

**影响**：知道 Call-ID（UDP 抓包或通话参与方）即可用任意 tag 发 BYE，MCS 回 200 并向另一条腿发 BYE，直接拆掉通话。B 腿 Call-ID 可预测（`mcs-<UnixNano>-<seq>-b0`）。

**最小修复**
- 用 `sip.DialogIDFromRequestUAS(req)` 与 `c.a.ID`/`c.b.ID` 比较；不匹配 481。
- CSeq 过旧回 500（RFC 3261 §12.2.2），且**不要** `hangup`。
- 对 INVITE/BYE/CANCEL 增加源地址 ACL 或鉴权（独立问题）。

---

### P1-6 录音/转码用错编码：codecA 而非 B answer 选中的 codecB

**位置**：[call.go:356](internal/sipserver/call.go#L356)、[call.go:643-644](internal/sipserver/call.go#L643-L644)、[media.go:122-156](internal/sipserver/media.go#L122-L156)、[media.go:304-311](internal/sipserver/media.go#L304-L311)

**违反**：RFC 3264 §6.1（双方选定的是 answer 的 PT，主叫按 answer 发送）、RFC 4733（telephone-event 不能当音频载荷）。

`c.codecA = codecFor(offer)` 取的是**主叫 offer 的首选编码**；但 MCS 把 B 的 answer 原样回给 A，A 实际发送的是 **B answer 选中的编码**。A 同时 offer `0 8`、B 选 `8` 时：

- `media.transcode: true`：`transcodeRTP(pkt, PCMU, PCMA)` 把真实的 PCMA 当 PCMU 解码再编码，对端听到噪声；
- `transcode: false`（默认）：载荷透传，但录音 `decodeG711(payload, c.codecA)` 把 PCMA 按 u-law 解，主叫声道录音全是噪声；
- PT 101（telephone-event）/13（CN）在开转码时会被改写成 0/8 并按 G.711 处理，DTMF/开锁按键失效；
- `transcodeRTP` 用 `pkt[12:]`，忽略 CSRC/扩展头。

**最小修复**：A 腿的 codec 用 B answer 的 PT/编码（`codecB`）更新；转码前按 PT 查表，101/13/未知 PT 透传；按头部长度计算真实 payload 偏移。默认 `transcode=false`，所以现场影响主要是录音 A 声道；开转码时会直接影响通话。

---

### P1-7 SDP `m=audio 0` 被改成可用中继端口

**位置**：[sdp.go:204-214](internal/sipserver/sdp.go#L204-L214)、[call.go:515-523](internal/sipserver/call.go#L515-L523)

**违反**：RFC 4566 §5.14（m= 端口 0 表示该流不使用）、RFC 3264 §5/§6（拒绝流时保持端口 0，不得使用）。

`rewriteSDPWithCrypto` 处理 `m=audio` 时不看原端口，直接 `fields[1] = strconv.Itoa(audioPort)`。B 腿以 `m=audio 0` 合法拒绝音频时，A 会收到一个“音频端口已建立”的 200 OK，但 B 腿没有媒体目的地址，`relay.send` 返回 `relay peer not learned`，主叫全程静音。临时 overlay 测试已确认：`m=audio 0 → m=audio 20000 + a=rtcp:20000`。

同一函数给每个同类型 m= 段写同一个中继端口；多音频段会串流/混 SSRC（RFC 4566 §5.14 对此语义未定义）。

**最小修复**：原端口为 0 时保留 0，跳过 `a=rtcp`/`a=crypto` 插入，并按“流被拒”处理（对 A 回 488 或至少不声称该流可用）；同类型多段各自分配端口，或明确只支持单段并在入口拒绝。

---

## 2. 与现场测试现象的直接对应

### 2.1 “注册失败/401 循环”很可能不是 Digest 算法，而是数据库密码与 config 不一致

日志 `.run/lan-overnight.log:5515-5600` 显示 1003/1004 反复 `register auth failed`，而 uasim 1001 正常。核对本地数据库（不打印密码值）：

```
1001 length=9  matches config pass-1001
1002 length=9  matches config pass-1002
1003 length=4  does NOT match config pass-1003
1004 length=4  does NOT match config pass-1004
```

`store.NewWithDB`（[store.go:64-90](internal/store/store.go#L64-L90)）在数据库非空时**以数据库为唯一事实来源**，config.yaml 的设备密码不会再次导入。因此：

- 如果话机是按 `config.yaml` 的 `pass-1003`/`pass-1004` 配置的，服务端却用数据库里的 4 位密码校验，就会永远 401；
- 反之，如果话机密码等于数据库密码，则应该能注册；日志中的失败说明至少一侧不一致。

这不是 RFC 问题，但它是“真机测试低级错误”的高概率根因。建议先核对 1003/1004 在设备管理页的密码与话机配置，或清空/迁移数据库后重新导入。

### 2.2 注册租期

- 1002 的 Contact `expires=3704` 被服务端夹到 `ttl=300`，但 200 会把 3704 原样回显；终端若按 3704 刷新，5 分钟后服务端判离线。
- 1004 的 Contact `expires=0` 仍被注册为 `ttl=300`，注销意图被忽略。

这两条与 P1-2 是同一根因，建议优先修，因为它会造成“注册看起来成功，过几分钟呼入 404/480”的间歇性故障。

### 2.3 CANCEL 与“接通无声”

- 主叫在振铃阶段挂断，目前不会取消 B 腿；现场表现为被叫继续响、或接起来后双方无声，最后 MCS 记录 `no_answer`。
- B 腿 200 后本地校验失败会给主叫回空 200；现场表现为“接通了但没有声音/没有视频”，话单却可能显示 failed，两侧状态不一致。

---

## 3. P2/P3 规范清理清单

| # | 问题 | 位置 | 规范 | 建议 |
|---|---|---|---|---|
| 1 | 405 无 `Allow`；未知方法一律 405 而非 501 | [server.go:344-347](internal/sipserver/server.go#L344-L347) | RFC 3261 §8.2.1、§21.4.6、§21.5.2 | 405 加 `Allow`；已知未实现 405，完全不认识 501 |
| 2 | `Require` 未处理（100rel/timer 等） | [call.go:145-222](internal/sipserver/call.go#L145-L222) | RFC 3261 §8.2.2.3、RFC 3262、RFC 4028 | 不支持 → 420 + `Unsupported` |
| 3 | OPTIONS 200 缺 `Supported/Accept/Accept-Encoding/Accept-Language` | [server.go:337-342](internal/sipserver/server.go#L337-L342) | RFC 3261 §11.2（SHOULD） | 补齐；`Allow` 用 `srv.RegisteredMethods()` 生成 |
| 4 | 非 SDP body 回 488 而非 415；空 body 不做晚 offer | [call.go:165-178](internal/sipserver/call.go#L165-L178) | RFC 3261 §8.2.3、§21.4.13；RFC 3264 §4 | 校验 `Content-Type`；不支持 415；晚 offer 至少明确策略 |
| 5 | 2xx 后 64*T1 无 ACK 不 BYE、无 CDR | [call.go:652-663](internal/sipserver/call.go#L652-L663) | RFC 3261 §13.3.1.4 | 启动 ACK 超时看护，超时 BYE + finish；库 64*T1 后返回 nil，应用无感知 |
| 6 | 已应答/迟到 CANCEL 落 `handleCancel`：回 200 并拆线；会议/寻呼还会 `stop(false)` 或对已 200 的 INVITE 发 487 | [call.go:942-967](internal/sipserver/call.go#L942-L967) | RFC 3261 §9.2 | 无匹配 INVITE 事务 → 481，不改变会话；不要对已发 200 的 INVITE 再发 487 |
| 7 | 会议/寻呼 BYE 走裸 `tx.Respond` 而非 `ReadBye`；BYE/ACK 竞态 200 重传；paging HTTP stop 不发 BYE | [call.go:880-933](internal/sipserver/call.go#L880-L933)、[conference.go:757-781](internal/sipserver/conference.go#L757-L781)、[paging.go:98-105](internal/sipserver/paging.go#L98-L105) | RFC 3261 §12.2.2、§15 | 用 `dss.ReadBye`；保留 Call-ID→dss 短生命周期映射到 INVITE 事务结束；主动 stop 时 BYE |
| 8 | 487 To-tag 与 100/180 不一致 | 库 [transaction_server_tx_fsm.go:304](.gomodcache/github.com/emiago/sipgo@v1.7.3/sip/transaction_server_tx_fsm.go#L304) | RFC 3261 §8.2.6.2 | sipgo 上游 bug；应用侧难干净修，建议提 issue/patch |
| 9 | 会议/寻呼/广播对 SAVP offer 回 RTP/AVP；required 不生效 | [conference.go:833-848](internal/sipserver/conference.go#L833-L848)、[paging.go:46-56](internal/sipserver/paging.go#L46-L56)、[broadcast.go:393-406](internal/sipserver/broadcast.go#L393-L406) | RFC 4568 §5.1.2、RFC 3264 §6.1 | 文档已声明未实现；至少 SAVP offer 必须 488，不能降级；required 下广播应拒绝启动或告警 |
| 10 | RTCP 无 a=rtcp 时用 RTP 端口而非 RTP+1；忽略 a=rtcp 地址；同端口未声明 rtcp-mux | [media.go:57-69](internal/sipserver/media.go#L57-L69)、[sdp.go:85-97](internal/sipserver/sdp.go#L85-L97)、[sdp.go:189-191](internal/sipserver/sdp.go#L189-L191) | RFC 3550 §11、RFC 3605、RFC 5761 §4 | 默认 RTP+1；采用 a=rtcp 地址；同端口输出 a=rtcp-mux 或独立 RTCP socket |
| 11 | 会议 answer 忽略协商 PT、拒视频删 m=video、方向恒 sendrecv | [conference.go:930-955](internal/sipserver/conference.go#L930-L955)、[conference.go:975-985](internal/sipserver/conference.go#L975-L985) | RFC 3264 §6.1 | 用实际 offered PT；拒绝视频输出 `m=video 0`；方向按 offer 映射 |
| 12 | 广播 ACK 后 codec/地址校验失败不 BYE；5s 超时可拖到 32s；抢占时新 INVITE 早于旧 BYE | [broadcast.go:341-367](internal/sipserver/broadcast.go#L341-L367)、[broadcast.go:515-531](internal/sipserver/broadcast.go#L515-L531)、[broadcast.go:774-784](internal/sipserver/broadcast.go#L774-L784) | RFC 3261 §13.2.2.4、§15、§17.1.1.2 | ACK 后失败统一 BYE；媒体与 INVITE 解耦；抢占先等旧会话 doneCh |
| 13 | SRTP 只取第一条 a=crypto（首条不支持就失败）；answer tag 恒 1 | [sdp.go:105-116](internal/sipserver/sdp.go#L105-L116)、[srtp.go:52-74](internal/sipserver/srtp.go#L52-L74) | RFC 4568 §4.1/§5.1.2/§5.1.3 | 解析全部 (tag,suite,key)，按顺序选第一条支持项，answer 回显该 tag |
| 14 | pion/srtp 默认关闭 SRTP/SRTCP 重放保护 | [srtp.go:76-81](internal/sipserver/srtp.go#L76-L81) | RFC 3711 §3.3.2（RECOMMENDED） | 传 `srtp.SRTPReplayProtection(64)` / `SRTCPReplayProtection(64)` |
| 15 | 改 `o=` 不递增 sess-version | [sdp.go:230-241](internal/sipserver/sdp.go#L230-L241) | RFC 4566 §5.2、RFC 3264 §8 | sess-version++（或生成 MCS 自己的 o=） |
| 16 | `c=` 只认 `IP4`、媒体级 c= 被折叠、IPv6 半改写 | [sdp.go:40-41](internal/sipserver/sdp.go#L40-L41) | RFC 4566 §5.7 | 按 m= 段保存 c=；IPv6 要么完整支持（udp6）要么 488 |
| 17 | 末段无 a= 行时插入尾随空串，产生媒体段内空行 | [sdp.go:259-271](internal/sipserver/sdp.go#L259-L271) | RFC 4566 §5 | flush 前剔除空行；任何 m= 都当媒体边界 |
| 18 | `isRTCP` 只看第二字节 192-223；M=1 PT 64-95 的 RTP 会被误判 | [media.go:158-160](internal/sipserver/media.go#L158-L160) | RFC 5761 §4 | 校验版本/长度/PT；避免 64-95 或独立 RTCP 端口 |
| 19 | `checkSRTPPolicy` 忽略 `m=video 0` | [call.go:1196-1211](internal/sipserver/call.go#L1196-L1211) | RFC 4566 §5.14 | 用 `HasVideo && VideoPort>0` 判断 |
| 20 | 非法 `Expires`（abc/-1）被当 0 注销 | [server.go:375-394](internal/sipserver/server.go#L375-L394) | RFC 3261 §20.19、§10.3 | 400；区分“未提供”和“显式 0” |
| 21 | `Contact:*` 缺 Expires 被当普通注册 | [server.go:280-334](internal/sipserver/server.go#L280-L334) | RFC 3261 §10.2.2 | 仅允许 `Expires: 0` 且单 Contact，否则 400 |
| 22 | 已知但离线的分机返回 404 而非 480 | [call.go:159-163](internal/sipserver/call.go#L159-L163) | RFC 3261 §21.4.4/§21.4.17 | 区分“不存在”与“存在但离线” |
| 23 | `handleInfo` 对任意 INFO 一律 200 | [call.go:969-971](internal/sipserver/call.go#L969-L971) | RFC 3261 §12.2.2、RFC 2976 | 无对话 481；Content-Type 不支持 415 |
| 24 | relay/rec/audioPT/codec 字段无锁读写 | [call.go:350](internal/sipserver/call.go#L350)、[call.go:714-759](internal/sipserver/call.go#L714-L759)、[call.go:794-826](internal/sipserver/call.go#L794-L826)、[webrtc.go:84-93](internal/sipserver/webrtc.go#L84-L93) | 实现正确性 | 统一 stateMu 或 atomic；`videoTap` 已在锁内，不算 |
| 25 | `Alert-Info`/`X-MCS-*`/`advertise` 配置值可含 CRLF | [broadcast.go:322-328](internal/sipserver/broadcast.go#L322-L328) | RFC 3261 §7.3.1/§25.1 | 配置校验拒绝 CR/LF/CTL；advertise 按 IP/FQDN 校验 |
| 26 | `Server`/`User-Agent` 恒 `MCS/0.1`，与实际 0.16.3 不符 | [server.go:24](internal/sipserver/server.go#L24) | 版本声明（非 MUST） | 从 `main.version` 注入 |
| 27 | 503 未带 `Retry-After`；license 超限用 403 | [server.go:300-307](internal/sipserver/server.go#L300-L307) | RFC 3261 §21.5.4（MAY） | 容量问题用 503 + Retry-After |
| 28 | `Allow` 硬编码，与 handler 可能漂移 | [server.go:339](internal/sipserver/server.go#L339) | 维护性 | 用 `srv.RegisteredMethods()` |

> 说明：第 9/10/11/12 项均已在专项复核中从 P1 下调为 P2（第 12 项的“ACK 后不 BYE”在现场存在非 PCMU/c=0.0.0.0 终端时可升 P1）；第 13/14 项属 SRTP 互操作/纵深防御，P2。

---

## 4. 建议修复顺序

1. **先修 P0-1 + P1-1 + P1-2**：CANCEL、B 腿 200 失败路径、REGISTER 绑定/租期。这三类直接对应“振铃/接通/注册”现场故障，改动局部、可测。
2. **再修安全面**：P1-3 Digest、P1-5 BYE tag。至少先做“拒绝/校验”而不是静默放行。
3. **再修媒体面**：P1-6 codec、P1-7 m=audio 0；随后 P2-2 RTCP、P2-3 会议 PT、P2-5 SRTP crypto/replay。
4. **最后做 P2 规范清理**，其中 405 Allow、Require 420、415、ACK 超时、会议 BYE/ACK 建议随上一个迭代一起做。

### 必须补的回归用例

- 主叫振铃中 CANCEL：B 腿收到 CANCEL；`ActiveCalls` 归零；CDR 为 canceled。
- B 腿 200 后 SRTP/SDP 校验失败：A 收 488/480；B 收到 ACK+BYE；无僵尸对话。
- REGISTER：无 Contact 查询返回当前绑定；Contact 带实际 expires；同时带 Expires 与 Contact expires；非法 Expires；`Contact:*`；长租期（3704）被夹到 300 后回显 300。
- Digest：uri 不匹配、缺 qop、重放 nc、nonce 过期带 stale。
- 对话内 re-INVITE：命中对话返回 488/501，不覆盖旧 call。
- BYE 错误 tag/CSeq：481/500，不拆线。
- 会议：动态 PT、m=video 0、sendonly/recvonly。
- 广播：codec 不符、晚到 200、抢占顺序。
- `go test -race ./internal/sipserver`。

---

## 5. 已排除的误报 / 非问题

以下项经复核确认**由 sipgo 正确处理**或属于已声明的产品取舍，不应作为缺陷：

- 100 Trying 自动补发、To-tag（普通响应）、Via/rport/received、Record-Route 复制、Content-Length、非 2xx 的 ACK（客户端事务自动）、2xx 重传。
- 正常呼叫的 From/To/Call-ID/CSeq/Contact/Route 构造；`DialogClientSession.Do` 会自动补齐并递增 CSeq，`UnlockCall` 手工 INFO 不带这些头是正确用法。
- 广播优先级方向（数值越小优先级越高）与测试一致；定时广播不会向离线终端发 INVITE。
- 401 vs 407、B 腿 401/407 映射 480、486/480 的基本区分。
- G.711/Opus 能力边界、仅 IPv4、不生成 RTCP、SDES 而非 DTLS-SRTP 等产品取舍。
- `serverName` 版本串只影响排查，不是 RFC MUST；`Allow` 硬编码本身不是缺陷（缺 Allow 的 405 才是）。
- “CANCEL 在 200 后应停止会议/混音”不成立：RFC 3261 §9.2 明确已有最终响应时 CANCEL 无效果；会议成员应继续，直到 BYE/房间删除。该预期已从清单删除。

---

## 6. 审查方法与证据

- 6 个专项 agent：注册/鉴权、呼叫对话、SDP/RTP/SRTP、会议/寻呼、广播/出站、横向消息审查。
- 2 个独立复核 agent 对候选逐条“确认/部分确认/误报”，并修正了严重性与规范章节（例如 405 应为 §21.4.6；CANCEL 未匹配是 SHOULD 481；SRTP 会议是已声明能力限制、不能定 P0；RTCP/会议 PT 下调 P2）。
- 3 个临时复现测试（报告生成后删除，不进入仓库）：
  - `TestReproCancelDoesNotReachBLeg`
  - `TestReproBleg200ThenFailure`
  - `TestReproRegisterResponseContact`
- 关键规范：RFC 3261、3262、3264、3265、3550、3551、3605、3711、4566、4568、4733、5761、7616；sipgo v1.7.3、pion/srtp v3.1.3 源码。
- 现场证据：`.run/lan-overnight.log`（注册租期、FAILED 日志）、`.run/uasim-1001.out`（Timer_B 超时，证据不足，未单独定缺陷）。

> 说明：本报告是代码/协议审查，不包含第三方认证结论；P0/P1 为工程优先级，不是 RFC 官方分级。


---

## 7. 首轮修复记录（2026-11-27）

本轮只修 P0-1、P1-1、P1-2，未改动其他条目；未重启正在运行的服务。

### 7.1 CANCEL（P0-1）

- `handleInvite` 在 `ReadInvite` 之后监听 `dss.Context().Done()`，把 sipgo 的 CANCEL/事务终止信号转成 `c.cancel()`，让 `tryTarget` 的 `WaitAnswer` 取消并向 B 腿发 CANCEL。
- B 腿已 200 时先 ACK，再 `Bye`，避免主叫已取消而 B 腿悬挂。
- `handleCancel` 改为只回 481：该回调只在 sipgo 找不到匹配 INVITE 事务时触发，按 RFC 3261 §9.2 不应拆会话。
- 新增 `TestCancelDuringRingingCancelsBLeg`：主叫收到 180 后 CANCEL，断言 B 腿收到 CANCEL、`ActiveCalls` 归零。

### 7.2 B 腿 200 后的失败路径（P1-1）

- `lastCode` 继续保留 B 腿最终状态用于 CDR；`bridge` 只把 3xx–6xx 作为主叫的最终响应，2xx 本地失败统一改回 480/488，不再把 200 当失败码直传。
- `WaitAnswer` 成功后立即用独立 3s 上下文 ACK B 腿；再做 SDP/SRTP/媒体校验。
- 所有 2xx 后的失败路径统一走 `failAnsweredTarget`：`Bye` B 腿、释放 relay/录音；最终给主叫回 480/488，而不是空 200。
- 增加 B 腿 answer 必须含可用 audio 端口和媒体地址的检查；`m=audio 0`、空 SDP 不再被当作已接通。
- 新增 `TestBleg200InvalidSDPRejected`：B 腿回 200 空 SDP，断言主叫收到 480、B 腿收到 BYE、无残留活动呼叫。

### 7.3 REGISTER 绑定/租期（P1-2）

- `registrationTTL` 改为 Contact 的 `expires` 参数优先，其次 `Expires`，最后本地默认值；非法/负值回 400，不再静默按 0 注销。
- 无 Contact 的 REGISTER 查询返回当前绑定；`Contact:*` 仅允许单个 Contact + `Expires: 0`，否则 400。
- 200 OK 的 Contact 由服务端按实际授予的 ttl 生成 `;expires=<ttl>`，不再原样回显请求里的过期值；移除顶层 `Expires`。
- 新增 `store.Binding` 返回当前 Contact 与剩余租期，供查询响应使用。
- 新增 `TestRegisterBindingSemantics`：正常注册的 expires、无 Contact 查询、Contact expires 优先级、非法 Expires、`Contact:*` 的 400/注销。
- 多 Contact 仍只存第一条（已加 warn 日志）；完整多绑定需要 store/schema 改造，未在本轮范围内。

### 7.4 验证

```text
go test ./...                         # 全部通过
go test -race ./internal/sipserver \
  -run 'TestCancelDuringRingingCancelsBLeg|TestBleg200InvalidSDPRejected|TestRegisterBindingSemantics|TestCallRelayAndRecording|TestAlarmEscalationTimeout'
                                      # 通过
go vet ./internal/sipserver ./internal/store
                                      # 无输出
```

改动文件：
- `internal/sipserver/call.go`
- `internal/sipserver/server.go`
- `internal/store/store.go`
- 新增测试：`internal/sipserver/cancel_test.go`、`internal/sipserver/call_bleg200_test.go`、`internal/sipserver/register_binding_test.go`


---

## 8. 第二批修复记录（P1-3 / P1-4 / P1-5）

### 8.1 Digest 校验与重放防护（P1-3）

- `Authenticator.Challenge` 的 nonce 从 `ts:mac` 改为 `ts:random:mac`，避免同一秒内两次挑战复用 nonce 导致 nc 重放表误判；`nonceParts` 兼容旧格式。
- `Verify` 现在要求：`realm` 精确匹配、`qop=auth`、`nc` 为 8 位十六进制、`cnonce` 非空、digest-uri 与实际 Request-URI 的 scheme/user/host/port 一致（允许缺省端口和参数差异）。
- 增加 per-nonce/username 的 nc 单调检查，重复/更小的 nc 直接拒绝；过期但 MAC 有效的 nonce 返回 `stale=true`，401 挑战带 `stale=true`。
- 新增 `digest_security_test.go`：正确摘要、重放、uri 不匹配、qop 降级、过期 nonce、nc 长度、nonce 唯一性、等价 URI。

> 兼容性提示：严格 qop/nc/uri 校验会拒绝不符合 RFC 的终端。真机升级后建议先验证注册；若某型号 401 循环，抓包确认它是缺 qop/nc 还是 digest-uri 使用了错误主机。

### 8.2 对话内 re-INVITE（P1-4）

- `handleInvite` 入口用 `sip.DialogIDFromRequestUAS` 识别 To-tag；命中已知对话（A 腿、B 腿、会议、寻呼）回 **488 Not Acceptable Here**，未知对话回 **481 Call/Transaction Does Not Exist**，不再落到“按 Contact 用户 mcs 找分机 → 404”。
- `hasSIPDialog` 同时比较 A 腿 UAS dialog ID、B 腿 UAC dialog ID、会议/寻呼 `dss.ID`。
- 新增 `reinvite_test.go`：构造已建立对话，发送 re-INVITE，断言 488。

> 真正的 re-INVITE 媒体重协商仍未实现；当前策略是明确拒绝，保持原对话继续，而不是误建新呼叫。

### 8.3 BYE/ACK 对话校验（P1-5）

- `handleBye` 不再只按 Call-ID 查找：A 腿用 `DialogIDFromRequestUAS` 与 `c.a.ID` 比较，B 腿用 `DialogIDFromRequestUAC` 与 `c.b.ID` 比较；不匹配回 481。
- CSeq 过旧时回 **500**（RFC 3261 §12.2.2），且不再继续 `hangup`。
- 会议/寻呼的 BYE 改用 `p.dss.ReadBye` / `ps.dss.ReadBye`（之前是裸 `tx.Respond`），同时完成 CSeq 校验、200 响应、对话结束和 INVITE 事务终止。
- `handleAck` 同样先校验 dialog ID，避免错误 ACK 把对话置 Confirmed。
- 新增 `bye_spoof_test.go`：错误 To-tag 的 BYE 得到 481，且不拆除对话；`callee_bye_test.go` 验证 B 腿主动 BYE 能正确结束通话；现有 `TestCallRelayAndRecording` 验证 A 腿正确 BYE 仍正常。
- 广播的 BYE 仍只按 Call-ID（P2，未在第二批修）。

### 8.4 验证

```text
go test ./internal/sipserver/ -count=1        # 通过
go test -race ./internal/sipserver \
  -run 'TestDigestVerifySecurity|TestReInviteRejected|TestByeWithWrongDialogTagRejected|TestCancelDuringRingingCancelsBLeg|TestBleg200InvalidSDPRejected|TestRegisterBindingSemantics|TestCallRelayAndRecording|TestConference'
                                               # 通过
go vet ./internal/sipserver ./internal/store  # 无输出
```

改动文件：
- `internal/sipserver/digest.go`
- `internal/sipserver/call.go`
- `internal/sipserver/server.go`
- 新增测试：`internal/sipserver/digest_security_test.go`、`internal/sipserver/reinvite_test.go`、`internal/sipserver/bye_spoof_test.go`、`internal/sipserver/callee_bye_test.go`


---

## 9. 第三批修复记录（P1-6 / P1-7）

### 9.1 codec/录音/转码（P1-6）

- B 腿 answer 解析后，A 腿实际发送的是 answer 选中的 codecB；`ra.codec`、录音 `writeA`、浏览器音频 `audioCodec` 全部改用 `codecB`，`audioPT` 改用 B answer 的 PT，不再用 A offer 的首选 codec。
- `transcodeRTP` 只对 PCMU/PCMA 互转；PT 101（telephone-event）/13（CN）直接透传；按 RTP 头长度（CSRC/扩展头）计算 payload 偏移，保留完整头部。
- 新增 `TestTranscodePreservesEventsAndHeaders`：telephone-event 不被改写，CSRC/扩展头保持不变。

> `codecA` 仍保留为 offer 侧日志字段，不参与媒体路径。

### 9.2 SDP m=audio 0（P1-7）

- `rewriteSDPWithCrypto` 遇到 `m=audio 0` 时保留端口 0，不再改写成中继端口；该媒体段不插入 `a=rtcp`/`a=crypto`。
- 用 `mediaPort` 记录每个媒体段实际端口，避免把禁用视频/音频段当成活动流。
- 新增 `TestRewriteSDPPreservesDisabledAudio`。
- **仍有限制**：同一 SDP 中出现多个同类型 `m=` 段时仍共用一个中继端口（P2）；完整多流分配需要按媒体段分配 relay。

### 9.3 验证

```text
go test ./internal/sipserver/ -count=1        # 通过
go test -race ./internal/sipserver \
  -run 'TestDigestVerifySecurity|TestReInviteRejected|TestByeWithWrongDialogTagRejected|TestCancelDuringRingingCancelsBLeg|TestBleg200InvalidSDPRejected|TestRegisterBindingSemantics|TestCallRelayAndRecording|TestConference|TestTranscodePreservesEventsAndHeaders|TestRewriteSDPPreservesDisabledAudio'
                                               # 通过
go vet ./internal/sipserver ./internal/store  # 无输出
```

改动文件：
- `internal/sipserver/call.go`
- `internal/sipserver/media.go`
- `internal/sipserver/sdp.go`
- `internal/sipserver/webrtc.go`
- 新增测试：`internal/sipserver/audio_test.go`（追加）、`internal/sipserver/sdp_test.go`（追加）


---

## 10. 第四批修复记录（P2 批次）

### 10.1 SIP 方法/扩展/内容类型

- 405 响应现在带 `Allow`（[server.go:397-404](internal/sipserver/server.go#L397-L404)），与 OPTIONS 共用 `allowedMethods`。
- 新增 `rejectUnsupportedRequire`：对 `Require` 中的任何不支持 option-tag 回 **420 Bad Extension + Unsupported**；应用于 REGISTER、OPTIONS、INVITE（[server.go:414-434](internal/sipserver/server.go#L414-L434)、[call.go:146-150](internal/sipserver/call.go#L146-L150)）。
- INVITE body 的 `Content-Type` 存在且不是 `application/sdp` 时回 **415 + Accept: application/sdp**（[call.go:151-159](internal/sipserver/call.go#L151-L159)）。
- 新增 `protocol_test.go`：OPTIONS Allow、MESSAGE 405+Allow、Require:100rel→420+Unsupported、非 SDP body→415+Accept。

### 10.2 SRTP 会议/寻呼/广播与 crypto 选择

- 会议/寻呼遇到 SAVP/SAVPF、或 `srtp_mode=required` 时回 488，不再明文降级（[conference.go:840-850](internal/sipserver/conference.go#L840-L850)、[paging.go:51-63](internal/sipserver/paging.go#L51-L63)）。
- `StartBroadcast`/`StartLiveBroadcast` 在 `srtp_mode=required` 时直接返回错误（广播仍无 SRTP 实现）。
- `parseSDP` 在同一条 m= 的多条 `a=crypto:` 中选择**第一条受支持的 suite**，而不是盲取第一条（[sdp.go:110-123](internal/sipserver/sdp.go#L110-L123)）。
- `checkSRTPPolicy` 增加 suite 支持检查；video 只在 `VideoPort>0` 时参与策略判断。
- `srtpKey.context()` 开启 `SRTPReplayProtection(128)` 和 `SRTCPReplayProtection(128)`（[srtp.go:88-90](internal/sipserver/srtp.go#L88-L90)）。
- 新增 `TestParseSDPSelectsSupportedCrypto`、`TestSRTPPolicyRejectsUnsupportedSuite`。

### 10.3 会议 SDP

- `conferenceSDP` 现在使用 `conferenceCodec` 协商出的实际 PT（支持动态 PT），不再固定回 0/8。
- 只要 offer 里有 m=video，answer 一定保留该行；不接受视频时输出 `m=video 0 RTP/AVP <offered PT>`，不再直接删除（[conference.go:993-1013](internal/sipserver/conference.go#L993-L1013)）。
- 新增 `TestConferenceSDPUsesOfferedPT`。
- 方向属性仍固定 `a=sendrecv`（P2，未在本批处理）。

### 10.4 SDP / RTCP 细节

- 改 `o=` 地址时递增 `sess-version`（[sdp.go:293-305](internal/sipserver/sdp.go#L293-L305)）。
- `flush` 时清除媒体段内的空行，避免输出非法 SDP（[sdp.go:195-205](internal/sipserver/sdp.go#L195-L205)）。
- `isRTCP` 增加版本/最小长度检查，减少把畸形 RTP 当 RTCP（[media.go:208-213](internal/sipserver/media.go#L208-L213)）。
- `parseSDP` 保存 `a=rtcp:` 中的独立地址（`AudioRTCPIP`/`VideoRTCPIP`）；中继发送 RTCP 时优先使用该地址（[sdp.go:85-111](internal/sipserver/sdp.go#L85-L111)、[media.go:57-96](internal/sipserver/media.go#L57-L96)）。
- 无 `a=rtcp` 且非 mux 时，RTCP 目的地默认 **RTP+1**（RFC 3550 §11），不再错发到 RTP 端口。
- 新增/更新测试：`TestRelayRTCPDefaultsToRTPPlusOne`、`TestIsRTCPRejectsNonVersion2`、`TestParseSDPRTCP`（含 a=rtcp 地址）、`TestSDPRewriteTransportAddresses`（o= 版本递增）。

### 10.5 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    指定用例通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

### 10.6 仍未处理（P2）

- 广播 invite 的 5s ctx 实际可拖到 Timer B 32s；`wg.Wait` 阻塞启动。
- 广播 ACK 后 codec/地址校验失败仍未统一 BYE（本轮只修了 SDP/SRTP/协议面）。
- 会议 answer 方向恒 sendrecv；寻呼 answer 的 PT/方向仍固定。
- 同一 SDP 多同类型 m= 仍共用一个 relay 端口。
- SDP IPv6 / 媒体级 c= 仍未完整处理。
- `a=rtcp` 同端口输出仍未补 `a=rtcp-mux`。
- SRTP answer 的 crypto tag 恒为 1。
- 2xx 无 ACK 超时不 BYE；INFO 无对话仍 200；版本串 `MCS/0.1` 未注入。


---

## 11. 第五批修复记录（剩余 P2）

### 11.1 状态机与并发

- `call` 的 relay/recorder/tap/codec/audioPT 字段统一用 `stateMu` 保护；`finish`、`cleanupAttempt` 只做一次快照后释放资源，`tryTarget` 的写也持锁；消除 `-race` 下的字段竞争（[call.go:415-430](internal/sipserver/call.go#L415-L430)、[call.go:825-870](internal/sipserver/call.go#L825-L870)、[call.go:890-930](internal/sipserver/call.go#L890-L930)）。
- 增加 2xx ACK 看护：`handleAck` 记录 `ackAt`；`watchAck` 在 64×T1 后仍未收到 ACK 时 `hangup(true)`，用 BYE 结束 B 腿（RFC 3261 §13.3.1.4）。
- `INFO` 改为按 dialog ID 校验：无匹配对话 481；body 非空且 Content-Type 不是 `application/dtmf-relay`/`application/dtmf` 时 415 + Accept（[call.go`handleInfo`]）。
- 已知但离线分机返回 **480**，仅真正不存在的分机返回 404（[call.go:159-180](internal/sipserver/call.go#L159-L180)）。
- 广播在 ACK 成功后立即登记 endpoint；codec/地址校验失败统一 `Bye`，`finish` 也会清理已 ACK 但未 active 的 dialog。
- HTTP `PagingStop` 现在对 SIP 寻呼发送 BYE（`stopWithBye`），不再只本地关闭媒体。

### 11.2 协议/能力声明

- OPTIONS 200 补 `Accept`/`Accept-Encoding`/`Accept-Language`/`Supported`；`Allow` 由 `srv.RegisteredMethods()` 生成，405 与 OPTIONS 共用（[server.go:387-425](internal/sipserver/server.go#L387-L425)）。
- `sipserver.SetVersion` 从 `cmd/mcs` 注入构建版本，SIP `Server`/`User-Agent` 不再是硬编码 `MCS/0.1`（[server.go:24-48](internal/sipserver/server.go#L24-L48)）。
- license 上限从 403 改为 **503 + Retry-After: 30**。
- 配置值进入 SIP 头前统一 `safeSIPValue` 去除 CR/LF/NUL（advertise/domain/Alert-Info/X-MCS-*/From/To）。
- `parseSDP` 识别 `a=sendonly/recvonly/inactive`；会议 answer 按 RFC 3264 取反方向，寻呼默认 `recvonly`（对端 recvonly/inactive 时 `inactive`）。
- 会议/寻呼协商 PT 使用 offer 的实际 PT，支持动态 PT；寻呼 `readRTP` 按协商 PT/编码解析。
- IPv6 `c=`、同一 SDP 多同类型 m=、PT 64–95（RTP/RTCP 同端口歧义）在 INVITE/会议/寻呼入口直接 488；B leg 同样在 ACK+BYE 后判失败。
- 媒体级 `c=` 按 audio/video 分别保存并使用；RTCP 使用 `a=rtcp` 的独立地址。
- SRTP answer 的 `a=crypto` 标签沿用 offer 的 tag（`newSRTPKeyWithTag`）。

### 11.3 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

新增/更新测试：`info_status_test.go`、`protocol_test.go`、`srtp_test.go`、`sdp_test.go`、`conference_test.go`、`relay_test.go`、`audio_test.go` 等。

### 11.4 剩余项

无。CANCEL 200 To-tag 已在第 16 节通过本地 sipgo fork 修复。


---

## 12. 第六批修复记录（广播启动延迟）

### 12.1 广播首答即起播

原 `run()` 使用 `wg.Wait()` 等所有 endpoint 的 `invite()` 返回；只要一个终端不回 1xx，sipgo 的 `WaitAnswer` 会阻塞到 Timer B（约 32s），整场广播（含已接听终端）都被拖住。

现在改为：

- 每个 endpoint 的 `invite()` 成功后置 `ep.active` 并 `signalReady()`。
- `run()` 等待 **首个 endpoint 就绪**、`inviteCtx` 超时（默认 5s）或 stop，三者之一；首个就绪即开始 `sendFrames`/`sendLive`。
- 其余 invite 继续在后台跑；如果它们在广播结束前接听，会加入同一 `sendPacket` 的 active 列表。
- `finish` 设置 `finished`；迟到的 invite 在 ACK 后检查 `finished`，若已结束则立即 `Bye`，不会留下僵尸 dialog。
- `finish` 仍对 `active || dcs != nil` 的 endpoint 发 BYE。

现有广播测试全部通过；一个不响应的终端只会留下自己的 invite goroutine 到 Timer B，不再阻塞整场广播。

### 12.2 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

### 12.3 剩余未处理

无（CANCEL 200 To-tag 已在第 16 节修复）。


---

## 13. 第七批修复记录（独立 RTCP socket + 487 To-tag）

### 13.1 独立 RTCP socket

- `relay` 现在同时绑定 RTP 和独立 RTCP 两个 UDP socket（`media.go`）。
- `rewriteSDPWithCrypto` 增加 `audioRTCPPort`/`videoRTCPPort` 参数；SDP 中的 `a=rtcp:<port>` 指向独立 RTCP 端口，不再与 RTP 同端口。
- `relay.send` 对 RTCP 发往 `rtcpConn`（mux 时仍走 RTP socket）；`readRTCP` 单独读取、解密 SRTCP 并转发。
- 现有 `a=rtcp-mux` offer 仍走 RTP socket 解复用；非 mux 场景不再有“同端口无 mux”问题。
- 新增/更新 `TestRelayH264PTAndRTCPPort`、`TestRelayRTCPDefaultsToRTPPlusOne`、SDP rewrite 测试。

### 13.2 487 To-tag

- `ReadInvite` 之后把 UAS 生成的 To-tag 复制回 `tx.origin` 的 To header；事务层随后生成的 487 与 100/180/200 使用同一个 tag。
- 同一逻辑应用到会议/寻呼的 `ReadInvite`（`copyInviteToTag`）。
- `TestCancelDuringRingingCancelsBLeg` 增加断言：487 的 To-tag 必须等于 180 的 To-tag。

> CANCEL 的 200 OK 仍由事务层从 CANCEL 请求本身构造，To-tag 可能不一致；这是 sipgo 内部行为，应用侧只能等上游修复。

### 13.3 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```


---

## 14. 第八批修复记录（会议/寻呼 RTCP）

### 14.1 会议 RTCP

- `conferenceParticipant` 增加音频/视频独立 RTCP socket（`rtcpConn`/`videoRTCPConn`）。
- `conferenceSDP` 为 audio/video 写入 `a=rtcp:<独立端口> IN IP4 <host>`；会议不再只声明 RTP。
- 会议视频 PLI 改用 peer 的 `a=rtcp` 地址（缺省 RTP+1），不再固定 `videoRemote.Port+1`。
- 新增 drain 协程消耗入站 RTCP，避免 ICMP port unreachable；停止时关闭 socket。
- `TestConferenceSDPUsesOfferedPT` 增加 audio RTCP 端口断言。

### 14.2 寻呼 RTCP

- `pagingSession` 增加 `rtcpConn`；`pagingSDP` 写入 `a=rtcp:<独立端口>`；停止时关闭。
- 新增 `TestPagingSDPRTCPAndDirection`。

### 14.3 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

### 14.4 剩余项

无（CANCEL 200 To-tag 已在第 16 节修复）。


---

## 15. 第九批修复记录（晚 offer / offerless INVITE）

### 15.1 实现

- 新增 `handleLateOfferInvite`/`lateOfferBridge`（`late_offer.go`）：
  - INVITE 无 SDP 时，`ReadInvite` 后向主叫回 **200 + MCS 生成的 offer**（晚 offer 当前只提供 PCMU，避免 A/B 两侧独立选择 codec 导致不匹配；独立 RTP/RTCP 端口）。
  - 同时向 B 腿发 INVITE（同样 codec 的 offer）；B 腿 200 后 ACK。
  - 主叫 ACK 携带 answer；`handleAck` 把 ACK body 投递到 `lateAnswerCh`。
  - 解析 A/B 两侧 answer，配置 relay、录音、RTCP 地址，启动媒体。
  - 任一侧失败/超时则 BYE 对端并结束；A 侧 200 已建立时不再发 4xx。
- `handleInvite` 的空 body 分支不再直接 488（`srtp_mode=required` 仍 488，因为未实现晚 offer 的 SDTP 协商）。
- `call` 增加 `lateAnswerCh`；正常 offer/answer 路径不受影响。

### 15.2 测试

`late_offer_test.go`：
- 主叫发无 SDP INVITE；
- MCS 回 200 + offer；
- 主叫 ACK 带 answer；
- B 腿自动应答；
- 断言通话进入 answered、BYE 后归零。

### 15.3 验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

### 15.4 剩余项

无。CANCEL 200 To-tag 已在第 16 节通过本地 sipgo fork 修复。


---

## 16. 第十批修复记录（CANCEL 200 To-tag / sipgo 本地 fork）

### 16.1 本地 fork

- 将 sipgo v1.7.3 复制到 `third_party/sipgo`（保留 LICENSE，移除非必要测试/示例）。
- 应用 `patches/sipgo-cancel-200-totag.patch` 与 `patches/sipgo-cancel-nil-response.patch`（后者修复 CANCEL response 为空时的上游 panic）：
  - 在 `sip/transaction_layer.go` 中，匹配到 INVITE 服务端事务后，先用
    `tx.origin.To()` 的 tag 填充 CANCEL 200 的 To 头，再发送。
- 主 `go.mod` 增加：
  ```text
  replace github.com/emiago/sipgo => ./third_party/sipgo
  ```

### 16.2 回归测试

新增 `cancel_totag_test.go`，用 raw sipgo client 发送 INVITE/CANCEL，断言：

- 180 的 To-tag
- CANCEL 200 的 To-tag
- 487 的 To-tag

三者一致。

应用补丁前测试失败：

```text
To-tags differ: 180="74bd2b52-..." CANCEL200="2dcefaca-..." 487="74bd2b52-..."
```

应用本地 fork 后通过。

### 16.3 最终验证

```text
go test ./...                         全部通过
go test -race ./internal/sipserver    全部通过
go vet ./internal/sipserver ./internal/store
                                      无输出
```

### 16.4 说明

- 运行中的 `mcs` 仍是旧二进制，**未重启服务**；重新构建/重启后生效。
- 本地 fork 用于 CANCEL 200 To-tag 与 CANCEL 空 response panic 两个上游修复；sipgo 发版后建议移除 `replace` 并恢复官方模块。
