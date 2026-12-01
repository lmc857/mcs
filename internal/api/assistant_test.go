package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"mcs/internal/store"
)

// newAssistantTestServer 构造只启用智能助手相关接口的测试服务器。
// withDB=false 时 db 为 nil，走包内内存兜底。
func newAssistantTestServer(t *testing.T, withDB bool) (*Server, *httptest.Server, *store.DB) {
	t.Helper()
	var db *store.DB
	if withDB {
		var err error
		db, err = store.OpenDB(filepath.Join(t.TempDir(), "mcs.db"))
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
	}
	srv := New(store.New(nil), store.NewCDRStore(10), store.NewAlarmStore(10), nil, t.TempDir(), "test", WithDB(db))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if db != nil {
			_ = db.Close()
		}
	})
	return srv, ts, db
}

func resetAssistantMemory() {
	assistantMemMu.Lock()
	assistantMemRaw = ""
	assistantMemSet = false
	assistantMemMu.Unlock()
}

func assistantRequest(t *testing.T, method, url, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, raw
}

func decodeAssistantView(t *testing.T, raw []byte) assistantConfigView {
	t.Helper()
	var view assistantConfigView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode config view: %v (body=%s)", err, raw)
	}
	return view
}

func decodeAssistantError(t *testing.T, raw []byte) (code, message string) {
	t.Helper()
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode error body: %v (body=%s)", err, raw)
	}
	return payload.Code, payload.Message
}

// parseAssistantFrames 按 SSE 规则把响应体拆成数据帧。
func parseAssistantFrames(t *testing.T, raw []byte) []assistantFrame {
	t.Helper()
	frames := make([]assistantFrame, 0, 4)
	for _, block := range strings.Split(string(raw), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		if !strings.HasPrefix(block, "data: ") {
			t.Fatalf("非法 SSE 帧: %q", block)
		}
		var frame assistantFrame
		if err := json.Unmarshal([]byte(strings.TrimPrefix(block, "data: ")), &frame); err != nil {
			t.Fatalf("解析 SSE 帧失败: %v (frame=%q)", err, block)
		}
		frames = append(frames, frame)
	}
	return frames
}

func TestAssistantConfigDefaults(t *testing.T) {
	resetAssistantMemory()
	defer resetAssistantMemory()
	_, ts, _ := newAssistantTestServer(t, false)

	code, raw := assistantRequest(t, http.MethodGet, ts.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	view := decodeAssistantView(t, raw)
	if !view.Enabled {
		t.Fatalf("enabled 默认应为 true: %+v", view)
	}
	if view.Provider != "openai" {
		t.Fatalf("provider = %q", view.Provider)
	}
	if view.BaseURL != "" {
		t.Fatalf("base_url 默认应为空: %q", view.BaseURL)
	}
	if view.Model != "deepseek-chat" {
		t.Fatalf("model = %q", view.Model)
	}
	if view.Temperature != 0.3 {
		t.Fatalf("temperature = %v", view.Temperature)
	}
	if view.MaxTokens != 800 {
		t.Fatalf("max_tokens = %d", view.MaxTokens)
	}
	if view.TimeoutS != 60 {
		t.Fatalf("timeout_s = %d", view.TimeoutS)
	}
	if view.SystemPrompt != "" {
		t.Fatalf("system_prompt 默认应为空: %q", view.SystemPrompt)
	}
	if view.HasAPIKey {
		t.Fatal("has_api_key 默认应为 false")
	}
}

func TestAssistantConfigSaveAndMask(t *testing.T) {
	_, ts, db := newAssistantTestServer(t, true)

	code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"`+htttpsLikeBase()+`/","model":"deepseek-chat","api_key":"sk-secret-123",`+
			`"temperature":0.7,"max_tokens":1024,"timeout_s":30,"system_prompt":"自定义提示词"}`)
	if code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", code, raw)
	}
	view := decodeAssistantView(t, raw)
	if !view.HasAPIKey {
		t.Fatalf("保存密钥后 has_api_key 应为 true: %+v", view)
	}
	if view.BaseURL != htttpsLikeBase() {
		t.Fatalf("base_url 尾部 / 应被去掉: %q", view.BaseURL)
	}
	if view.Temperature != 0.7 || view.MaxTokens != 1024 || view.TimeoutS != 30 {
		t.Fatalf("数值字段未保存: %+v", view)
	}
	if view.SystemPrompt != "自定义提示词" {
		t.Fatalf("system_prompt 未保存: %q", view.SystemPrompt)
	}
	if strings.Contains(string(raw), "sk-secret-123") {
		t.Fatalf("响应泄漏了 api_key: %s", raw)
	}

	// GET 同样不回显密钥。
	code, raw = assistantRequest(t, http.MethodGet, ts.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("get status = %d", code)
	}
	if strings.Contains(string(raw), "sk-secret-123") {
		t.Fatalf("GET 泄漏了 api_key: %s", raw)
	}
	if !decodeAssistantView(t, raw).HasAPIKey {
		t.Fatal("GET has_api_key = false")
	}

	// 密钥确实落库（服务端重启后仍在）。
	if stored, ok := db.GetSetting("assistant"); !ok || !strings.Contains(stored, "sk-secret-123") {
		t.Fatalf("配置未持久化: %q", stored)
	}

	// 换一个 Server 实例共用同一个 DB，配置应保持。
	srv2 := New(store.New(nil), store.NewCDRStore(10), store.NewAlarmStore(10), nil, t.TempDir(), "test", WithDB(db))
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	code, raw = assistantRequest(t, http.MethodGet, ts2.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("second server get status = %d", code)
	}
	view = decodeAssistantView(t, raw)
	if view.BaseURL != htttpsLikeBase() || view.Model != "deepseek-chat" || !view.HasAPIKey {
		t.Fatalf("重启后配置丢失: %+v", view)
	}

	// api_key 空字符串视为不改。
	code, raw = assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config", `{"api_key":""}`)
	if code != http.StatusOK {
		t.Fatalf("empty api_key status = %d body=%s", code, raw)
	}
	if !decodeAssistantView(t, raw).HasAPIKey {
		t.Fatal("空 api_key 覆盖了已保存的密钥")
	}

	// clear_api_key 清空密钥。
	code, raw = assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config", `{"clear_api_key":true}`)
	if code != http.StatusOK {
		t.Fatalf("clear status = %d body=%s", code, raw)
	}
	if decodeAssistantView(t, raw).HasAPIKey {
		t.Fatal("clear_api_key 没有清空密钥")
	}
	if stored, _ := db.GetSetting("assistant"); strings.Contains(stored, "sk-secret-123") {
		t.Fatalf("clear_api_key 后库里仍有密钥: %q", stored)
	}
}

func TestAssistantConfigCorruptSettingFallsBack(t *testing.T) {
	_, ts, db := newAssistantTestServer(t, true)

	// 坏数据按默认值处理，不 panic、不返回 500。
	if err := db.SetSetting("assistant", "{not-json"); err != nil {
		t.Fatal(err)
	}
	code, raw := assistantRequest(t, http.MethodGet, ts.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	view := decodeAssistantView(t, raw)
	if !view.Enabled || view.Model != "deepseek-chat" || view.Temperature != 0.3 || view.MaxTokens != 800 || view.TimeoutS != 60 {
		t.Fatalf("坏数据没有回落到默认值: %+v", view)
	}

	// 部分字段：缺省字段保持默认值。
	if err := db.SetSetting("assistant", `{"enabled":false}`); err != nil {
		t.Fatal(err)
	}
	code, raw = assistantRequest(t, http.MethodGet, ts.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	view = decodeAssistantView(t, raw)
	if view.Enabled || view.Model != "deepseek-chat" || view.TimeoutS != 60 || view.Provider != "openai" {
		t.Fatalf("部分字段没有合并默认值: %+v", view)
	}
}

func TestAssistantConfigMemoryFallback(t *testing.T) {
	resetAssistantMemory()
	defer resetAssistantMemory()
	_, ts, _ := newAssistantTestServer(t, false)

	code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"http://127.0.0.1:11434/v1","model":"qwen2.5","api_key":"sk-local"}`)
	if code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", code, raw)
	}
	// 同时起第二个无 DB 的实例，验证包内内存兜底共享。
	_, ts2, _ := newAssistantTestServer(t, false)
	code, raw = assistantRequest(t, http.MethodGet, ts2.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("get status = %d", code)
	}
	view := decodeAssistantView(t, raw)
	if view.BaseURL != "http://127.0.0.1:11434/v1" || view.Model != "qwen2.5" || !view.HasAPIKey {
		t.Fatalf("内存兜底未生效: %+v", view)
	}
}

func TestAssistantConfigValidation(t *testing.T) {
	_, ts, _ := newAssistantTestServer(t, true)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"file scheme", `{"base_url":"file:///etc/passwd"}`, "base_url"},
		{"ftp scheme", `{"base_url":"ftp://example.com"}`, "base_url"},
		{"no host", `{"base_url":"http://"}`, "base_url"},
		{"temperature high", `{"temperature":2.5}`, "temperature"},
		{"temperature low", `{"temperature":-0.1}`, "temperature"},
		{"max_tokens low", `{"max_tokens":10}`, "max_tokens"},
		{"max_tokens high", `{"max_tokens":99999}`, "max_tokens"},
		{"timeout low", `{"timeout_s":5}`, "timeout_s"},
		{"timeout high", `{"timeout_s":600}`, "timeout_s"},
		{"model too long", fmt.Sprintf(`{"model":%q}`, strings.Repeat("m", 121)), "model"},
		{"prompt too long", fmt.Sprintf(`{"system_prompt":%q}`, strings.Repeat("提", 4001)), "system_prompt"},
		{"bad json", `{"base_url":`, "JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config", tc.body)
			if code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", code, raw)
			}
			errCode, message := decodeAssistantError(t, raw)
			if errCode != "VALIDATION_FAILED" {
				t.Fatalf("code = %q body=%s", errCode, raw)
			}
			if !strings.Contains(message, tc.want) {
				t.Fatalf("message = %q, 期望包含 %q", message, tc.want)
			}
		})
	}

	// 校验失败不应改动已保存配置。
	code, raw := assistantRequest(t, http.MethodGet, ts.URL+"/api/v1/assistant/config", "")
	if code != http.StatusOK {
		t.Fatalf("get status = %d", code)
	}
	view := decodeAssistantView(t, raw)
	if view.BaseURL != "" || view.Model != "deepseek-chat" || view.Temperature != 0.3 || view.HasAPIKey {
		t.Fatalf("校验失败污染了配置: %+v", view)
	}

	// 空对象合法，且不改动任何字段。
	code, raw = assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config", `{}`)
	if code != http.StatusOK {
		t.Fatalf("empty update status = %d body=%s", code, raw)
	}
}

func TestAssistantChatNotConfigured(t *testing.T) {
	_, ts, _ := newAssistantTestServer(t, true)
	code, raw := assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/chat",
		`{"messages":[{"role":"user","content":"你好"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	errCode, message := decodeAssistantError(t, raw)
	if errCode != "ASSISTANT_NOT_CONFIGURED" || message == "" {
		t.Fatalf("code=%q message=%q", errCode, message)
	}
}

func TestAssistantChatValidation(t *testing.T) {
	_, ts, _ := newAssistantTestServer(t, true)
	valid := `{"enabled":true,"base_url":"http://127.0.0.1:1/v1","api_key":"sk-x"}`
	if code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config", valid); code != http.StatusOK {
		t.Fatalf("setup config status = %d body=%s", code, raw)
	}

	longContent := strings.Repeat("啊", 6001)
	many := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		many = append(many, `{"role":"user","content":"hi"}`)
	}
	cases := []struct {
		name string
		body string
	}{
		{"no messages", `{"messages":[]}`},
		{"last is assistant", `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`},
		{"system role", `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"hi"}]}`},
		{"too many", fmt.Sprintf(`{"messages":[%s]}`, strings.Join(many, ","))},
		{"content too long", fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, longContent)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/chat", tc.body)
			if code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", code, raw)
			}
			if errCode, _ := decodeAssistantError(t, raw); errCode != "VALIDATION_FAILED" {
				t.Fatalf("code = %q body=%s", errCode, raw)
			}
		})
	}
}

func TestAssistantChatDisabled(t *testing.T) {
	_, ts, _ := newAssistantTestServer(t, true)
	code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"enabled":false,"base_url":"http://127.0.0.1:1/v1","api_key":"sk-x"}`)
	if code != http.StatusOK {
		t.Fatalf("setup config status = %d body=%s", code, raw)
	}
	code, raw = assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/chat",
		`{"messages":[{"role":"user","content":"你好"}]}`)
	if code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if errCode, _ := decodeAssistantError(t, raw); errCode != "ASSISTANT_DISABLED" {
		t.Fatalf("code = %q body=%s", errCode, raw)
	}
}

type assistantUpstreamCapture struct {
	auth    string
	payload assistantChatPayload
}

func TestAssistantChatStreamsDeltas(t *testing.T) {
	captured := make(chan assistantUpstreamCapture, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var rec assistantUpstreamCapture
		rec.auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &rec.payload)
		captured <- rec
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{
			"data: {\"choices\":[{\"delta\":{\"content\":\"当前\"}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"在线设备\"}}]}\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, line)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	_, ts, _ := newAssistantTestServer(t, true)
	code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"`+upstream.URL+`","api_key":"sk-test-key","model":"deepseek-chat","temperature":0.5}`)
	if code != http.StatusOK {
		t.Fatalf("setup config status = %d body=%s", code, raw)
	}

	chatBody := `{"messages":[{"role":"user","content":"现在有多少设备在线？"}],` +
		`"context":{"devices_total":15,"devices_online":4,"pending_alarms":0,"active_calls":0,` +
		`"version":"0.16.6","uptime_s":3600,"zones":["A 区（单播）","全区（组播）"],` +
		`"recent_alarms":[{"time":"2026-12-01 11:20:00","ext":"1001","name":"值班室","status":"pending"}]}}`

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/assistant/chat", strings.NewReader(chatBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	defer res.Body.Close()
	raw, err = io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read chat body: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", res.StatusCode, raw)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", res.Header.Get("Cache-Control"))
	}
	if res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("x-accel-buffering = %q", res.Header.Get("X-Accel-Buffering"))
	}
	if strings.Contains(string(raw), "sk-test-key") {
		t.Fatalf("SSE 响应泄漏了 api_key: %s", raw)
	}

	frames := parseAssistantFrames(t, raw)
	if len(frames) != 3 {
		t.Fatalf("帧数 = %d, 期望 3: %s", len(frames), raw)
	}
	if frames[0].Type != "delta" || frames[0].Content != "当前" {
		t.Fatalf("第 1 帧 = %+v", frames[0])
	}
	if frames[1].Type != "delta" || frames[1].Content != "在线设备" {
		t.Fatalf("第 2 帧 = %+v", frames[1])
	}
	if frames[2].Type != "done" || frames[2].Model != "deepseek-chat" {
		t.Fatalf("第 3 帧 = %+v", frames[2])
	}

	rec := <-captured
	if rec.auth != "Bearer sk-test-key" {
		t.Fatalf("Authorization = %q", rec.auth)
	}
	if !rec.payload.Stream || rec.payload.Model != "deepseek-chat" || rec.payload.Temperature != 0.5 || rec.payload.MaxTokens != 800 {
		t.Fatalf("上游请求体 = %+v", rec.payload)
	}
	if len(rec.payload.Messages) != 2 || rec.payload.Messages[0].Role != "system" {
		t.Fatalf("上游 messages = %+v", rec.payload.Messages)
	}
	sys := rec.payload.Messages[0].Content
	for _, want := range []string{"MCS", "SIP", "当前运行数据", "在线 4 台", "1001", "A 区（单播）"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("系统提示词缺少 %q:\n%s", want, sys)
		}
	}
	if rec.payload.Messages[1].Role != "user" || rec.payload.Messages[1].Content != "现在有多少设备在线？" {
		t.Fatalf("用户消息 = %+v", rec.payload.Messages[1])
	}
}

func TestAssistantChatUpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
	}))
	defer upstream.Close()

	_, ts, _ := newAssistantTestServer(t, true)
	if code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"`+upstream.URL+`","api_key":"sk-bad"}`); code != http.StatusOK {
		t.Fatalf("setup config status = %d body=%s", code, raw)
	}
	code, raw := assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/chat",
		`{"messages":[{"role":"user","content":"你好"}]}`)
	if code != http.StatusOK {
		t.Fatalf("SSE 头已发出，status 应为 200，实际 = %d body=%s", code, raw)
	}
	frames := parseAssistantFrames(t, raw)
	if len(frames) != 1 || frames[0].Type != "error" {
		t.Fatalf("期望单个 error 帧: %s", raw)
	}
	if !strings.Contains(frames[0].Message, "上游返回 500") || !strings.Contains(frames[0].Message, "invalid api key") {
		t.Fatalf("error message = %q", frames[0].Message)
	}
	if len([]rune(frames[0].Message)) > assistantMaxErrMessage+1 {
		t.Fatalf("error message 过长: %d", len([]rune(frames[0].Message)))
	}
}

func TestAssistantTestEndpoint(t *testing.T) {
	captured := make(chan assistantChatPayload, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload assistantChatPayload
		_ = json.Unmarshal(body, &payload)
		captured <- payload
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"pong"}}]}`)
	}))
	defer upstream.Close()

	_, ts, _ := newAssistantTestServer(t, true)

	// 未配置密钥。
	code, raw := assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/test", "")
	if code != http.StatusBadRequest {
		t.Fatalf("未配置 status = %d body=%s", code, raw)
	}
	if errCode, message := decodeAssistantError(t, raw); errCode != "ASSISTANT_NOT_CONFIGURED" || !strings.Contains(message, "API Key") {
		t.Fatalf("code=%q message=%q", errCode, message)
	}

	if code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"`+upstream.URL+`","api_key":"sk-test","model":"deepseek-chat"}`); code != http.StatusOK {
		t.Fatalf("setup config status = %d body=%s", code, raw)
	}
	code, raw = assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/test", "")
	if code != http.StatusOK {
		t.Fatalf("test status = %d body=%s", code, raw)
	}
	var reply struct {
		Status    string  `json:"status"`
		Model     string  `json:"model"`
		LatencyMS float64 `json:"latency_ms"`
		Reply     string  `json:"reply"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatalf("decode test reply: %v body=%s", err, raw)
	}
	if reply.Status != "ok" || reply.Model != "deepseek-chat" || reply.Reply != "pong" || reply.LatencyMS < 0 {
		t.Fatalf("test reply = %+v", reply)
	}
	if payload := <-captured; payload.Stream || payload.MaxTokens != 8 {
		t.Fatalf("测试请求体 = %+v", payload)
	} else if len(payload.Messages) != 1 || payload.Messages[0].Content != "ping" {
		t.Fatalf("测试消息 = %+v", payload.Messages)
	}

	// 上游 401 → 502 ASSISTANT_FAILED。
	badUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
	}))
	defer badUpstream.Close()
	if code, raw := assistantRequest(t, http.MethodPut, ts.URL+"/api/v1/assistant/config",
		`{"base_url":"`+badUpstream.URL+`","api_key":"sk-bad"}`); code != http.StatusOK {
		t.Fatalf("setup bad config status = %d body=%s", code, raw)
	}
	code, raw = assistantRequest(t, http.MethodPost, ts.URL+"/api/v1/assistant/test", "")
	if code != 502 {
		t.Fatalf("bad upstream status = %d body=%s", code, raw)
	}
	if errCode, message := decodeAssistantError(t, raw); errCode != "ASSISTANT_FAILED" || !strings.Contains(message, "上游返回 401") {
		t.Fatalf("code=%q message=%q", errCode, message)
	}
}

// htttpsLikeBase 是合法 base_url 常量，避免在断言里到处写字面量。
func htttpsLikeBase() string {
	return "https://api.deepseek.com"
}
