package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 智能助手：OpenAI 兼容大模型代理 + 配置持久化 + SSE 流式转发。
// 配置存 SQLite 的 settings 表（key=assistant）；db 为 nil 时退化为包内内存值（并发安全）。

const (
	assistantSettingKey = "assistant"

	assistantDefaultModel       = "deepseek-chat"
	assistantDefaultTemperature = 0.3
	assistantDefaultMaxTokens   = 800
	assistantDefaultTimeoutS    = 60

	assistantMaxMessages    = 24
	assistantMaxContentLen  = 6000
	assistantMaxModelLen    = 120
	assistantMaxPromptLen   = 4000
	assistantMaxBaseURLLen  = 300
	assistantMaxUpstreamErr = 2048 // 上游错误体最多读 2KB
	assistantMaxErrMessage  = 300  // 对外错误摘要上限
)

// assistantDefaultSystemPrompt 是 system_prompt 留空时使用的内置提示词。
const assistantDefaultSystemPrompt = `你是 MCS 私有化融合通信服务器的运维智能助手，只在 MCS 管理控制台内使用。

MCS 部署在客户自己的局域网里，提供 SIP 注册、呼叫、录音、报警升级、广播、TTS、对讲、会议和授权管理。

回答要求：
1. 简洁、务实：先给结论或最可能的排查方向，再给可执行的步骤；
2. 只回答与 MCS 安装、配置、运维、排障相关的问题；明显无关的话题礼貌说明不在回答范围内；
3. 不确定就明确说“不确定”或“需要查看现场日志/配置”，不要编造 IP 地址、分机号、账号口令、设备型号或命令输出；
4. 高风险操作（重启服务、改网络配置、删除数据、恢复出厂、清理录音）要先提示备份并说明影响范围；
5. 使用中文回答；步骤较多时用简短的编号列表，不要输出无关内容。`

// assistantConfig 是落库的完整配置（api_key 明文只存在于服务端）。
type assistantConfig struct {
	Enabled      bool    `json:"enabled"`
	Provider     string  `json:"provider"`
	BaseURL      string  `json:"base_url"`
	Model        string  `json:"model"`
	APIKey       string  `json:"api_key"`
	Temperature  float64 `json:"temperature"`
	MaxTokens    int     `json:"max_tokens"`
	TimeoutS     int     `json:"timeout_s"`
	SystemPrompt string  `json:"system_prompt"`
}

// assistantConfigView 是接口响应体：api_key 只写不读。
type assistantConfigView struct {
	Enabled      bool    `json:"enabled"`
	Provider     string  `json:"provider"`
	BaseURL      string  `json:"base_url"`
	Model        string  `json:"model"`
	Temperature  float64 `json:"temperature"`
	MaxTokens    int     `json:"max_tokens"`
	TimeoutS     int     `json:"timeout_s"`
	SystemPrompt string  `json:"system_prompt"`
	HasAPIKey    bool    `json:"has_api_key"`
}

type assistantMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// assistantContextSnapshot 由浏览器上报的实时运行快照，字段全部可选。
type assistantContextSnapshot struct {
	DevicesTotal  *int     `json:"devices_total"`
	DevicesOnline *int     `json:"devices_online"`
	PendingAlarms *int     `json:"pending_alarms"`
	ActiveCalls   *int     `json:"active_calls"`
	Version       string   `json:"version"`
	UptimeS       *int64   `json:"uptime_s"`
	Zones         []string `json:"zones"`
	RecentAlarms  []struct {
		Time   string `json:"time"`
		Ext    string `json:"ext"`
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"recent_alarms"`
}

// assistantUpstreamChunk 兼容流式 delta 与非流式 message 两种响应。
type assistantUpstreamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type assistantChatPayload struct {
	Model       string             `json:"model"`
	Messages    []assistantMessage `json:"messages"`
	Stream      bool               `json:"stream"`
	Temperature float64            `json:"temperature"`
	MaxTokens   int                `json:"max_tokens"`
}

type assistantFrame struct {
	Type    string `json:"type"`
	Content string `json:"content,omitempty"`
	Model   string `json:"model,omitempty"`
	Message string `json:"message,omitempty"`
}

// db 为 nil 时的进程内兜底（测试/未启用持久化的环境）。
var (
	assistantMemMu  sync.Mutex
	assistantMemRaw string
	assistantMemSet bool
)

func defaultAssistantConfig() assistantConfig {
	return assistantConfig{
		Enabled:     true,
		Provider:    "openai",
		BaseURL:     "",
		Model:       assistantDefaultModel,
		Temperature: assistantDefaultTemperature,
		MaxTokens:   assistantDefaultMaxTokens,
		TimeoutS:    assistantDefaultTimeoutS,
	}
}

// normalize 把越界/缺省字段拉回默认值，用于读坏数据时自愈。
func (c *assistantConfig) normalize() {
	c.Provider = "openai"
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Model = strings.TrimSpace(c.Model)
	if c.Model == "" {
		c.Model = assistantDefaultModel
	}
	if c.Temperature < 0 || c.Temperature > 2 {
		c.Temperature = assistantDefaultTemperature
	}
	if c.MaxTokens < 64 || c.MaxTokens > 4096 {
		c.MaxTokens = assistantDefaultMaxTokens
	}
	if c.TimeoutS < 10 || c.TimeoutS > 180 {
		c.TimeoutS = assistantDefaultTimeoutS
	}
	if len([]rune(c.SystemPrompt)) > assistantMaxPromptLen {
		c.SystemPrompt = ""
	}
}

func (s *Server) readAssistantSetting() (string, bool) {
	if s.db != nil {
		return s.db.GetSetting(assistantSettingKey)
	}
	assistantMemMu.Lock()
	defer assistantMemMu.Unlock()
	if !assistantMemSet {
		return "", false
	}
	return assistantMemRaw, true
}

func (s *Server) loadAssistantConfig() assistantConfig {
	cfg := defaultAssistantConfig()
	raw, ok := s.readAssistantSetting()
	if !ok {
		return cfg
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return defaultAssistantConfig()
	}
	cfg.normalize()
	return cfg
}

func (s *Server) saveAssistantConfig(cfg assistantConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if s.db != nil {
		return s.db.SetSetting(assistantSettingKey, string(raw))
	}
	assistantMemMu.Lock()
	assistantMemRaw = string(raw)
	assistantMemSet = true
	assistantMemMu.Unlock()
	return nil
}

func assistantConfigResponse(cfg assistantConfig) assistantConfigView {
	return assistantConfigView{
		Enabled:      cfg.Enabled,
		Provider:     cfg.Provider,
		BaseURL:      cfg.BaseURL,
		Model:        cfg.Model,
		Temperature:  cfg.Temperature,
		MaxTokens:    cfg.MaxTokens,
		TimeoutS:     cfg.TimeoutS,
		SystemPrompt: cfg.SystemPrompt,
		HasAPIKey:    cfg.APIKey != "",
	}
}

// GET /api/v1/assistant/config
func (s *Server) assistantConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, assistantConfigResponse(s.loadAssistantConfig()))
}

// PUT /api/v1/assistant/config（仅管理员）
func (s *Server) assistantUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var req struct {
		Enabled      *bool    `json:"enabled"`
		Provider     string   `json:"provider"`
		BaseURL      *string  `json:"base_url"`
		Model        *string  `json:"model"`
		APIKey       *string  `json:"api_key"`
		ClearAPIKey  bool     `json:"clear_api_key"`
		Temperature  *float64 `json:"temperature"`
		MaxTokens    *int     `json:"max_tokens"`
		TimeoutS     *int     `json:"timeout_s"`
		SystemPrompt *string  `json:"system_prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "请求体不是合法的 JSON"})
		return
	}
	cfg := s.loadAssistantConfig()
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.BaseURL != nil {
		base, err := normalizeAssistantBaseURL(*req.BaseURL)
		if err != nil {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": err.Error()})
			return
		}
		cfg.BaseURL = base
	}
	if req.Model != nil {
		model := strings.TrimSpace(*req.Model)
		if len([]rune(model)) > assistantMaxModelLen {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "model 不能超过 120 个字符"})
			return
		}
		if model != "" {
			cfg.Model = model
		}
	}
	if req.Temperature != nil {
		if *req.Temperature < 0 || *req.Temperature > 2 {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "temperature 必须在 0 到 2 之间"})
			return
		}
		cfg.Temperature = *req.Temperature
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens < 64 || *req.MaxTokens > 4096 {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "max_tokens 必须在 64 到 4096 之间"})
			return
		}
		cfg.MaxTokens = *req.MaxTokens
	}
	if req.TimeoutS != nil {
		if *req.TimeoutS < 10 || *req.TimeoutS > 180 {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "timeout_s 必须在 10 到 180 之间"})
			return
		}
		cfg.TimeoutS = *req.TimeoutS
	}
	if req.SystemPrompt != nil {
		if len([]rune(*req.SystemPrompt)) > assistantMaxPromptLen {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "system_prompt 不能超过 4000 个字符"})
			return
		}
		cfg.SystemPrompt = *req.SystemPrompt
	}
	// api_key 只写不读：clear_api_key 优先，否则非空才覆盖，空字符串视为不改。
	if req.ClearAPIKey {
		cfg.APIKey = ""
	} else if req.APIKey != nil {
		if key := strings.TrimSpace(*req.APIKey); key != "" {
			cfg.APIKey = key
		}
	}
	cfg.Provider = "openai"
	if err := s.saveAssistantConfig(cfg); err != nil {
		writeJSON(w, 500, map[string]any{"code": "INTERNAL", "message": "保存智能助手配置失败"})
		return
	}
	writeJSON(w, 200, assistantConfigResponse(cfg))
}

// POST /api/v1/assistant/test（仅管理员）
func (s *Server) assistantTest(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	cfg := s.loadAssistantConfig()
	if cfg.APIKey == "" {
		writeJSON(w, 400, map[string]any{"code": "ASSISTANT_NOT_CONFIGURED", "message": "还没有配置 API Key"})
		return
	}
	if !assistantValidBaseURL(cfg.BaseURL) {
		writeJSON(w, 400, map[string]any{"code": "ASSISTANT_NOT_CONFIGURED", "message": "还没有配置 Base URL"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	payload, err := json.Marshal(assistantChatPayload{
		Model:       cfg.Model,
		Messages:    []assistantMessage{{Role: "user", Content: "ping"}},
		Stream:      false,
		Temperature: cfg.Temperature,
		MaxTokens:   8,
	})
	if err != nil {
		writeJSON(w, 500, map[string]any{"code": "INTERNAL", "message": "构造请求失败"})
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, assistantChatEndpoint(cfg), bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, 500, map[string]any{"code": "INTERNAL", "message": "构造请求失败"})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)

	start := time.Now()
	resp, err := assistantHTTPClient(cfg.TimeoutS).Do(req)
	if err != nil {
		writeJSON(w, 502, map[string]any{"code": "ASSISTANT_FAILED", "message": assistantClip(assistantTransportError(err), assistantMaxErrMessage)})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		summary := readAssistantErrorSummary(resp.Body)
		writeJSON(w, 502, map[string]any{"code": "ASSISTANT_FAILED", "message": assistantClip(fmt.Sprintf("上游返回 %d：%s", resp.StatusCode, summary), assistantMaxErrMessage)})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		writeJSON(w, 502, map[string]any{"code": "ASSISTANT_FAILED", "message": assistantClip(assistantTransportError(err), assistantMaxErrMessage)})
		return
	}
	var chunk assistantUpstreamChunk
	if err := json.Unmarshal(raw, &chunk); err != nil {
		writeJSON(w, 502, map[string]any{"code": "ASSISTANT_FAILED", "message": "上游返回了无法解析的响应"})
		return
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		writeJSON(w, 502, map[string]any{"code": "ASSISTANT_FAILED", "message": assistantClip(chunk.Error.Message, assistantMaxErrMessage)})
		return
	}
	reply := ""
	if len(chunk.Choices) > 0 {
		reply = chunk.Choices[0].Message.Content
	}
	writeJSON(w, 200, map[string]any{
		"status":     "ok",
		"model":      cfg.Model,
		"latency_ms": time.Since(start).Milliseconds(),
		"reply":      assistantClip(reply, 500),
	})
}

// POST /api/v1/assistant/chat —— SSE 流式转发，任何已登录角色可用。
func (s *Server) assistantChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []assistantMessage        `json:"messages"`
		Context  *assistantContextSnapshot `json:"context"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "请求体不是合法的 JSON"})
		return
	}
	if err := validateAssistantMessages(req.Messages); err != nil {
		writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": err.Error()})
		return
	}
	cfg := s.loadAssistantConfig()
	if cfg.BaseURL == "" || cfg.APIKey == "" || !assistantValidBaseURL(cfg.BaseURL) {
		writeJSON(w, 400, map[string]any{"code": "ASSISTANT_NOT_CONFIGURED", "message": "智能助手还没有配置，请先在设置里填写 API Key"})
		return
	}
	if !cfg.Enabled {
		writeJSON(w, 403, map[string]any{"code": "ASSISTANT_DISABLED", "message": "智能助手未启用"})
		return
	}

	messages := make([]assistantMessage, 0, len(req.Messages)+1)
	messages = append(messages, assistantMessage{
		Role:    "system",
		Content: assistantSystemPrompt(cfg.SystemPrompt, req.Context),
	})
	messages = append(messages, req.Messages...)
	payload, err := json.Marshal(assistantChatPayload{
		Model:       cfg.Model,
		Messages:    messages,
		Stream:      true,
		Temperature: cfg.Temperature,
		MaxTokens:   cfg.MaxTokens,
	})
	if err != nil {
		writeJSON(w, 500, map[string]any{"code": "INTERNAL", "message": "构造请求失败"})
		return
	}
	upsReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, assistantChatEndpoint(cfg), bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, 500, map[string]any{"code": "INTERNAL", "message": "构造请求失败"})
		return
	}
	upsReq.Header.Set("Content-Type", "application/json")
	upsReq.Header.Set("Accept", "text/event-stream")
	// 密钥只发给用户配置的 base_url。
	upsReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)

	// 从这里开始已是 SSE：上游任何失败都通过 error 帧返回。
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flushAssistant(w)

	resp, err := assistantHTTPClient(cfg.TimeoutS).Do(upsReq)
	if err != nil {
		writeAssistantFrame(w, assistantFrame{Type: "error", Message: assistantClip(assistantTransportError(err), assistantMaxErrMessage)})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		summary := readAssistantErrorSummary(resp.Body)
		writeAssistantFrame(w, assistantFrame{
			Type:    "error",
			Message: assistantClip(fmt.Sprintf("上游返回 %d：%s", resp.StatusCode, summary), assistantMaxErrMessage),
		})
		return
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 32*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			writeAssistantFrame(w, assistantFrame{Type: "done", Model: cfg.Model})
			return
		}
		var chunk assistantUpstreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // 忽略无法解析的行，保持流不中断
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			writeAssistantFrame(w, assistantFrame{Type: "error", Message: assistantClip(chunk.Error.Message, assistantMaxErrMessage)})
			return
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if text := chunk.Choices[0].Delta.Content; text != "" {
			if !writeAssistantFrame(w, assistantFrame{Type: "delta", Content: text}) {
				return // 客户端已断开
			}
		}
	}
	if err := scanner.Err(); err != nil && r.Context().Err() == nil {
		writeAssistantFrame(w, assistantFrame{Type: "error", Message: assistantClip("读取上游流式响应失败："+err.Error(), assistantMaxErrMessage)})
		return
	}
	// 上游没发 [DONE] 就结束，补一个 done 帧，浏览器据此收尾。
	writeAssistantFrame(w, assistantFrame{Type: "done", Model: cfg.Model})
}

func validateAssistantMessages(messages []assistantMessage) error {
	if len(messages) == 0 || len(messages) > assistantMaxMessages {
		return fmt.Errorf("messages 数量必须在 1 到 24 条之间")
	}
	for _, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("messages 里的 role 只能是 user 或 assistant")
		}
		if len([]rune(m.Content)) > assistantMaxContentLen {
			return fmt.Errorf("单条消息内容不能超过 6000 个字符")
		}
	}
	if messages[len(messages)-1].Role != "user" {
		return fmt.Errorf("最后一条消息必须是 user")
	}
	return nil
}

// normalizeAssistantBaseURL 校验并规范化用户填写的接口地址：只允许 http/https。
func normalizeAssistantBaseURL(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if len(v) > assistantMaxBaseURLLen {
		return "", fmt.Errorf("base_url 不能超过 300 个字符")
	}
	lower := strings.ToLower(v)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("base_url 必须以 http:// 或 https:// 开头")
	}
	u, err := url.Parse(v)
	if err != nil {
		return "", fmt.Errorf("base_url 不是合法的 URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("base_url 只支持 http/https 协议")
	}
	if u.Host == "" {
		return "", fmt.Errorf("base_url 缺少主机地址")
	}
	if u.User != nil {
		return "", fmt.Errorf("base_url 不能包含用户名或密码")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("base_url 不能包含查询参数或锚点")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func assistantValidBaseURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != "" && u.User == nil
}

func assistantChatEndpoint(cfg assistantConfig) string {
	return strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"
}

// assistantHTTPClient 使用独立客户端，超时取配置的 timeout_s；
// 重定向只允许同域名，避免把 Authorization 头带去别的主机。
func assistantHTTPClient(timeoutS int) *http.Client {
	if timeoutS <= 0 {
		timeoutS = assistantDefaultTimeoutS
	}
	return &http.Client{
		Timeout: time.Duration(timeoutS) * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("上游重定向次数过多")
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return errors.New("上游不允许跨域名重定向")
			}
			return nil
		},
	}
}

func assistantSystemPrompt(custom string, snap *assistantContextSnapshot) string {
	base := strings.TrimSpace(custom)
	if base == "" {
		base = assistantDefaultSystemPrompt
	}
	if extra := renderAssistantContext(snap); extra != "" {
		base += "\n\n" + extra
	}
	return base
}

// renderAssistantContext 把浏览器上报的快照渲染成一段中文运行数据。
func renderAssistantContext(snap *assistantContextSnapshot) string {
	if snap == nil {
		return ""
	}
	lines := make([]string, 0, 8)
	if snap.DevicesTotal != nil || snap.DevicesOnline != nil {
		total, online := -1, -1
		if snap.DevicesTotal != nil {
			total = assistantCount(*snap.DevicesTotal)
		}
		if snap.DevicesOnline != nil {
			online = assistantCount(*snap.DevicesOnline)
		}
		switch {
		case total >= 0 && online >= 0:
			lines = append(lines, fmt.Sprintf("- 设备：共 %d 台，在线 %d 台", total, online))
		case total >= 0:
			lines = append(lines, fmt.Sprintf("- 设备：共 %d 台", total))
		default:
			lines = append(lines, fmt.Sprintf("- 在线设备：%d 台", online))
		}
	}
	if snap.PendingAlarms != nil {
		lines = append(lines, fmt.Sprintf("- 待处理报警：%d 条", assistantCount(*snap.PendingAlarms)))
	}
	if snap.ActiveCalls != nil {
		lines = append(lines, fmt.Sprintf("- 进行中的通话：%d 路", assistantCount(*snap.ActiveCalls)))
	}
	version := assistantClip(snap.Version, 40)
	uptime := ""
	if snap.UptimeS != nil && *snap.UptimeS >= 0 {
		uptime = assistantUptime(*snap.UptimeS)
	}
	switch {
	case version != "" && uptime != "":
		lines = append(lines, "- 版本："+version+"，已运行 "+uptime)
	case version != "":
		lines = append(lines, "- 版本："+version)
	case uptime != "":
		lines = append(lines, "- 已运行 "+uptime)
	}
	zones := make([]string, 0, 6)
	for _, z := range snap.Zones {
		if len(zones) >= 12 {
			break
		}
		if name := assistantClip(z, 40); name != "" {
			zones = append(zones, name)
		}
	}
	if len(zones) > 0 {
		lines = append(lines, "- 广播分区："+strings.Join(zones, "、"))
	}
	alarmLines := make([]string, 0, 6)
	for i, a := range snap.RecentAlarms {
		if i >= 5 {
			break
		}
		parts := make([]string, 0, 4)
		if ts := assistantClip(a.Time, 20); ts != "" {
			parts = append(parts, ts)
		}
		if ext := assistantClip(a.Ext, 20); ext != "" {
			parts = append(parts, "分机 "+ext)
		}
		if name := assistantClip(a.Name, 30); name != "" {
			parts = append(parts, "（"+name+"）")
		}
		if status := assistantClip(a.Status, 20); status != "" {
			parts = append(parts, "状态 "+status)
		}
		if len(parts) > 0 {
			alarmLines = append(alarmLines, fmt.Sprintf("  - %s", strings.Join(parts, " ")))
		}
	}
	if len(alarmLines) > 0 {
		lines = append(lines, "- 最近报警：")
		lines = append(lines, alarmLines...)
	}
	if len(lines) == 0 {
		return ""
	}
	return "当前运行数据（浏览器实时上报，仅供参考）：\n" + strings.Join(lines, "\n")
}

func assistantCount(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1_000_000_000 {
		return 1_000_000_000
	}
	return v
}

func assistantUptime(secs int64) string {
	switch {
	case secs < 60:
		return fmt.Sprintf("%d 秒", secs)
	case secs < 3600:
		return fmt.Sprintf("%d 分", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%d 小时 %d 分", secs/3600, (secs%3600)/60)
	default:
		return fmt.Sprintf("%d 天 %d 小时", secs/86400, (secs%86400)/3600)
	}
}

// assistantClip 清理控制字符/换行并截断到 max 个字符。
func assistantClip(s string, max int) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)
	if max <= 0 {
		return s
	}
	rs := []rune(s)
	if len(rs) > max {
		return string(rs[:max]) + "…"
	}
	return s
}

func assistantTransportError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "请求上游超时"
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	}
	msg := assistantClip(err.Error(), 260)
	if msg == "" {
		return "请求上游失败"
	}
	return "请求上游失败：" + msg
}

// readAssistantErrorSummary 读取上游错误体（≤2KB）并尽量提取可读信息。
func readAssistantErrorSummary(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, assistantMaxUpstreamErr))
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "（空响应）"
	}
	var chunk assistantUpstreamChunk
	if err := json.Unmarshal(raw, &chunk); err == nil && chunk.Error != nil && chunk.Error.Message != "" {
		text = chunk.Error.Message
	}
	return assistantClip(text, assistantMaxErrMessage)
}

func flushAssistant(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeAssistantFrame 写一帧 SSE：data: {json}\n\n，并立刻 flush；返回 false 表示客户端已断开。
func writeAssistantFrame(w http.ResponseWriter, frame assistantFrame) bool {
	data, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return false
	}
	flushAssistant(w)
	return true
}
