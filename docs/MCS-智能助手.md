# MCS 智能助手

MCS 内置一个小型运维助手：控制台把用户问题发给大模型，服务端以 SSE 流式转发回答。
任何 OpenAI 兼容的服务都能接（OpenAI、DeepSeek、通义千问、Kimi、智谱、本地 Ollama/vLLM/LM Studio）。

- 需要联网（或局域网内可访问的模型服务）；MCS 本身不内置模型；
- 密钥只保存在服务器 SQLite 里，接口只返回 `has_api_key`，不回显明文；
- 只有管理员能改配置、测试连接；聊天接口对已登录的 admin/operator 开放（viewer 是只读角色，不能发 POST）。

## 1. 配置步骤

1. 登录控制台（admin），点右侧「智能助手」浮标打开面板（也可从总览快捷操作「问智能助手」进入）；
2. 点面板右上角齿轮（或在左侧会话栏底部点齿轮）打开「智能助手设置」；
3. 勾选“启用”，点一个服务商预设（或手填）接口地址 `base_url`（见下表）和模型名；
4. 粘贴 API Key；可选调整温度、最大回复长度、系统提示词（留空用内置中文提示词）；
5. 点“保存配置”，再点“测试连接”，提示 `连接正常 · 模型 · 延迟` 即连通；
6. 回到对话区提问。相当于每台服务器只需配一次，配置存在服务器上，所有人共用。

配置写入 SQLite `settings` 表（key = `assistant`），重启后保留；
没有启用数据库的环境退化为进程内存值，重启后回到默认值。

### 参数与取值范围

| 字段 | 默认 | 说明 |
| --- | --- | --- |
| `enabled` | `true` | 关闭后聊天接口返回 403 `ASSISTANT_DISABLED` |
| `provider` | `openai` | 固定 OpenAI 兼容协议，保留字段便于扩展 |
| `base_url` | 空 | 必须以 `http://` 或 `https://` 开头，结尾 `/` 自动去掉；不允许 `file://` 等协议 |
| `model` | `deepseek-chat` | 服务商侧的模型名，≤120 字符 |
| `api_key` | 空 | 只写不读；空字符串表示不修改，`clear_api_key: true` 才清空 |
| `temperature` | `0.3` | 0–2 |
| `max_tokens` | `800` | 64–4096 |
| `timeout_s` | `60` | 10–180，作为上游 HTTP 客户端超时 |
| `system_prompt` | 空 | 空 = 使用内置提示词；≤4000 字符 |

## 1.1 控制台界面说明

| 区域 | 说明 |
| --- | --- |
| 右侧浮标 | 固定在窗口右边缘的「智能助手」竖排按钮（唯一入口），任何页面都能点开；移动端变成右下角胶囊按钮 |
| 窗口位置 | 面板吸附在窗口右下角，不遮挡导航；拖动左上角手柄可调整大小（双击恢复默认），尺寸记在本机；窗口变窄时自动收起会话栏，标题栏出现「历史会话」按钮 |
| 左侧会话栏 | 本机保存的历史会话（`localStorage`，最多 30 个），支持搜索、点击切换、悬停删除；离线/刷新后仍在 |
| 对话区 | 显示 Markdown（加粗、列表、代码块、链接）；assistant 气泡悬停有「复制」；流式输出时可点「停止」中断 |
| 快捷提问 | 输入框上方的常用问题：设备在线情况 / 待处置报警 / 通话状态 / 怎么添加话机 / 广播怎么用 |
| 模式标签 | 面板右上角显示当前模式：`规则模式` 或 `LLM · <模型名>` |
| 助手设置 | 齿轮按钮打开；只有管理员可编辑，其他角色只读（会显示提示） |

### 规则模式（未配置 API Key）

不需要任何外部服务就能用，回答基于前端已有的实时数据：

- 设备：总数、在线/离线数量、在线率、离线分机清单；
- 报警：待处置报警列表（时间、来源、状态），并给出「去处置报警」跳转；
- 通话：活动通话数量与入口；
- 使用说明：广播/寻呼、会议、实时日志排障、版本与授权；
- 兜底：说明自己是规则模式，并引导去「助手设置」填 API Key。

规则模式的回答会带可点击的跳转按钮（如「打开设备管理」），点了直接切到对应页面。

### 权限

- `admin`：可改配置、测试连接、聊天；
- `operator`：可聊天（规则模式 + LLM 模式），不能改配置；
- `viewer`：只读角色，全局中间件会拦截 `POST`，因此不能发起聊天，界面会提示改为只读。

## 2. 支持的模型服务（base_url 示例）

| 服务 | base_url |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| DeepSeek | `https://api.deepseek.com`（或 `https://api.deepseek.com/v1`） |
| 通义千问 DashScope 兼容模式 | `https://dashscope.aliyuncs.com/compatible-mode/v1` |
| Kimi / Moonshot | `https://api.moonshot.cn/v1` |
| 智谱 GLM | `https://open.bigmodel.cn/api/paas/v4` |
| 本地 Ollama | `http://127.0.0.1:11434/v1` |
| 本地 vLLM / LM Studio | `http://<主机>:<端口>/v1` |

服务端实际请求 `{base_url}/chat/completions`，模型名按各服务商文档填写。

## 3. 接口速查

| 方法 | 路径 | 权限 | 说明 |
| --- | --- | --- | --- |
| GET | `/api/v1/assistant/config` | 已登录 | 读取配置（不含密钥，只给 `has_api_key`） |
| PUT | `/api/v1/assistant/config` | 管理员 | 保存配置，字段全部可选，缺省不改 |
| POST | `/api/v1/assistant/test` | 管理员 | 用已保存配置发一次 `ping`（`max_tokens: 8`），超时 20s |
| POST | `/api/v1/assistant/chat` | 已登录 | SSE 流式聊天 |

错误体统一为 `{"code":"...","message":"中文说明"}`：

| code | HTTP | 场景 |
| --- | --- | --- |
| `VALIDATION_FAILED` | 400 | 请求体不合法（URL、温度、token、消息条数等） |
| `ASSISTANT_NOT_CONFIGURED` | 400 | 还没填 `base_url` 或 `api_key` |
| `ASSISTANT_DISABLED` | 403 | 配置里 `enabled: false` |
| `ASSISTANT_FAILED` | 502 | `/assistant/test` 调用上游失败（消息含上游状态码与摘要） |

### curl 示例

```bash
# 读取配置（-b 带上控制台登录 Cookie）
curl -b cookie.txt http://127.0.0.1:8080/api/v1/assistant/config

# 保存配置：OpenAI 兼容服务 + 密钥
curl -b cookie.txt -X PUT http://127.0.0.1:8080/api/v1/assistant/config \
  -H 'Content-Type: application/json' \
  -d '{"enabled":true,"base_url":"https://api.deepseek.com","model":"deepseek-chat","api_key":"sk-...","temperature":0.3,"max_tokens":800,"timeout_s":60}'

# 测试连接
curl -b cookie.txt -X POST http://127.0.0.1:8080/api/v1/assistant/test

# 流式聊天（-N 关闭 curl 缓冲）
curl -N -b cookie.txt -X POST http://127.0.0.1:8080/api/v1/assistant/chat \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"现在有多少设备在线？"}]}'
```

## 4. SSE 帧格式

响应头：`Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-store`、
`X-Accel-Buffering: no`；每帧写完后立即 flush。

```text
data: {"type":"delta","content":"当前"}

data: {"type":"delta","content":"在线设备 4 台"}

data: {"type":"done","model":"deepseek-chat"}

```

异常（HTTP 头已按 SSE 200 发出后）用错误帧收尾：

```text
data: {"type":"error","message":"上游返回 401：invalid api key"}

```

- 浏览器断开连接时，服务端通过 `r.Context()` 一并取消上游请求；
- 上游 `data: [DONE]` 或流正常结束都会发 `done` 帧；
- 上游非 200 时读取响应体前 2KB 作为错误摘要（≤300 字符）。

### 聊天请求与上下文

```json
{
  "messages": [
    {"role": "user", "content": "现在有多少设备在线？"}
  ],
  "context": {
    "devices_total": 15,
    "devices_online": 4,
    "pending_alarms": 0,
    "active_calls": 0,
    "version": "0.16.6",
    "uptime_s": 3600,
    "zones": ["A 区（单播）", "全区（组播）"],
    "recent_alarms": [{"time": "2026-12-01 11:20:00", "ext": "1001", "name": "值班室", "status": "pending"}]
  }
}
```

校验：`messages` 1–24 条、role 只能是 `user`/`assistant`、单条内容 ≤6000 字符、
最后一条必须是 `user`。`context` 全部可选，服务端把它渲染成「当前运行数据」段落
附在系统提示词后面，不会替代系统提示词。

## 5. 内置系统提示词

`system_prompt` 留空时使用内置中文提示词，要点：

- 身份是 MCS 私有化融合通信服务器的运维助手（SIP 注册/呼叫/录音/报警升级/广播/TTS/对讲/会议/授权）；
- 只回答与系统安装、配置、运维、排障相关的问题；
- 简洁务实，先结论再步骤；
- 不确定时明确说不知道，不编造 IP、账号、命令；
- 高风险操作先提示备份和影响范围。

自定义提示词会完全替换内置内容，请自行保留上述安全约束。

## 6. 安全提示

- API Key 保存在服务器 SQLite 的 `settings` 表，只有管理员能改；接口永远不回显明文，日志也不打印；
- 密钥只发送给配置的 `base_url`；HTTP 客户端只允许同域名重定向，避免被跳到别的主机时带上 `Authorization`；
- `base_url` 只允许 `http://` / `https://`，拒绝 `file://`、`ftp://` 等协议，也不接受带用户名/密码的 URL；
- 建议使用 HTTPS；走公网模型服务时确认出口网络策略，不要把控制台直接暴露到公网；
- 聊天内容会发送给所选模型服务商，涉及客户隐私的问答请先评估合规要求；
- 智能助手只能“回答问题”，没有工具调用能力，不会直接改配置或操作设备。

## 7. 常见错误

| 现象 | 处理 |
| --- | --- |
| 聊天返回 400 `ASSISTANT_NOT_CONFIGURED` | 先在配置页填 `base_url` 和 API Key 并保存 |
| 聊天返回 403 `ASSISTANT_DISABLED` | 勾选“启用”后保存 |
| 测试连接 502 且提示“上游返回 401” | API Key 无效或无权限，检查密钥与账号余额 |
| 测试连接 502 且提示“上游返回 404” | `base_url` 少了 `/v1` 之类的路径前缀 |
| 流很慢或中途断开 | 检查到模型服务的网络与 `timeout_s`（默认 60s） |
| 回答跑题/编造 | 自定义 `system_prompt`，或换能力更强的模型 |

## 8. 实现位置

| 文件 | 内容 |
| --- | --- |
| `internal/api/assistant.go` | 配置读写、校验、系统提示词、SSE 转发、测试连接 |
| `internal/api/server.go` | 4 条路由注册（紧邻 TTS 路由） |
| `internal/api/assistant_test.go` | 配置默认值/掩码/校验、SSE 增量与错误帧、测试连接 |
