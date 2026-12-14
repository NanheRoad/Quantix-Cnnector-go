package service

import (
	"strings"
	"time"
)

type PrintAgentStatus struct {
	Enabled              bool      `json:"enabled"`
	Running              bool      `json:"running"`
	WorkerCount          int       `json:"worker_count"`
	ActiveJobs           int       `json:"active_jobs"`
	ServerURL            string    `json:"server_url"`
	ClientID             string    `json:"client_id"`
	JobType              string    `json:"job_type"`
	LastPollAt           time.Time `json:"last_poll_at"`
	LastPollDurationMS   int64     `json:"last_poll_duration_ms"`
	LastPollMessage      string    `json:"last_poll_message"`
	LastClaimAt          time.Time `json:"last_claim_at"`
	LastSuccessAt        time.Time `json:"last_success_at"`
	LastErrorAt          time.Time `json:"last_error_at"`
	LastError            string    `json:"last_error"`
	AgentStartedAt       time.Time `json:"agent_started_at"`
	CurrentJobCode       string    `json:"current_job_code"`
	CurrentStage         string    `json:"current_stage"`
	CurrentStageText     string    `json:"current_stage_text"`
	LastPrintDurationMS  int64     `json:"last_print_duration_ms"`
	LastReportDurationMS int64     `json:"last_report_duration_ms"`
	ClaimedCount         int       `json:"claimed_count"`
	SuccessCount         int       `json:"success_count"`
	FailedCount          int       `json:"failed_count"`
	SkippedCount         int       `json:"skipped_count"`
	ConsecutiveFailures  int       `json:"consecutive_failures"`
}

type PrintAgentJobRecord struct {
	Time         time.Time      `json:"time"`
	JobID        int            `json:"job_id"`
	JobCode      string         `json:"job_code"`
	TemplateCode string         `json:"template_code"`
	PrinterName  string         `json:"printer_name"`
	Status       string         `json:"status"`
	Message      string         `json:"message"`
	Result       map[string]any `json:"result"`
}

type PrintAgentEvent struct {
	Time           time.Time      `json:"time"`
	Mode           string         `json:"mode"`
	ModeText       string         `json:"mode_text"`
	JobID          int            `json:"job_id"`
	JobCode        string         `json:"job_code"`
	TemplateCode   string         `json:"template_code"`
	PrinterName    string         `json:"printer_name"`
	Stage          string         `json:"stage"`
	StageText      string         `json:"stage_text"`
	Status         string         `json:"status"`
	StatusText     string         `json:"status_text"`
	Message        string         `json:"message"`
	DurationMS     int64          `json:"duration_ms"`
	Detail         map[string]any `json:"detail,omitempty"`
	Recommendation string         `json:"recommendation,omitempty"`
}

func (s *PrintAgentService) Status() PrintAgentStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *PrintAgentService) Jobs(limit int) []PrintAgentJobRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > len(s.history) {
		limit = len(s.history)
	}
	out := make([]PrintAgentJobRecord, 0, limit)
	for i := len(s.history) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.history[i])
	}
	return out
}

func (s *PrintAgentService) Events(limit int) []PrintAgentEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > len(s.events) {
		limit = len(s.events)
	}
	out := make([]PrintAgentEvent, 0, limit)
	for i := len(s.events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.events[i])
	}
	return out
}

func (s *PrintAgentService) agentStartedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func historyState(outcome string, err error) string {
	if err != nil {
		return "sync_pending"
	}
	return outcome
}
func historyMessage(message string, err error) string {
	if err != nil {
		return message + "，等待补传结果"
	}
	return message
}

func (s *PrintAgentService) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.LastErrorAt = time.Now()
	s.status.LastError = strings.TrimSpace(err.Error())
}

func (s *PrintAgentService) pushHistory(item PrintAgentJobRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = append(s.history, item)
	if len(s.history) > 100 {
		s.history = s.history[len(s.history)-100:]
	}
}

func (s *PrintAgentService) pushEvent(item PrintAgentEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushEventLocked(item)
}

func (s *PrintAgentService) pushEventLocked(item PrintAgentEvent) {
	if item.Time.IsZero() {
		item.Time = time.Now()
	}
	item.ModeText = printAgentModeText(item.Mode)
	item.StageText = printAgentStageText(item.Stage)
	item.StatusText = printAgentEventStatusText(item.Status)
	if strings.TrimSpace(item.Recommendation) == "" {
		item.Recommendation = printAgentRecommendation(item.Stage, item.Message)
	}
	s.events = append(s.events, item)
	if len(s.events) > 200 {
		s.events = s.events[len(s.events)-200:]
	}
}

func printAgentModeText(mode string) string {
	switch strings.TrimSpace(mode) {
	case "pull":
		return "云端拉取"
	case "direct":
		return "远程直连"
	default:
		return "本地打印"
	}
}

func printAgentStageText(stage string) string {
	switch strings.TrimSpace(stage) {
	case "polling":
		return "云端拉取中"
	case "claimed":
		return "已认领任务"
	case "queued":
		return "等待打印槽"
	case "executing":
		return "调用 BarTender"
	case "reporting":
		return "回传结果"
	case "success":
		return "打印完成"
	case "failed":
		return "打印失败"
	case "skipped_old":
		return "跳过旧任务"
	case "skipped_expired":
		return "跳过过期任务"
	case "skipped_missing_created_at":
		return "跳过无创建时间任务"
	case "poll_error":
		return "拉取失败"
	case "no_job":
		return "云端无任务"
	case "direct_received":
		return "收到直连请求"
	default:
		return "处理中"
	}
}

func printAgentEventStatusText(status string) string {
	switch strings.TrimSpace(status) {
	case "running":
		return "进行中"
	case "ok":
		return "正常"
	case "failed":
		return "失败"
	case "waiting":
		return "等待中"
	case "skipped":
		return "已跳过"
	default:
		return "记录"
	}
}

func printAgentRecommendation(stage, message string) string {
	msg := strings.ToLower(strings.TrimSpace(message))
	switch {
	case strings.Contains(msg, "跳过旧任务") || strings.Contains(msg, "跳过过期任务"):
		return "如需打印该任务，请重新在 Quantix 创建新的打印请求，或临时关闭本机启动保护。"
	case strings.Contains(msg, "template mapping not found"):
		return "检查云打印配置里的模板编码和模板映射是否一致。"
	case strings.Contains(msg, "template not found"):
		return "检查本机 .btw 模板文件路径是否存在，路径需要在 Connector 所在电脑可访问。"
	case strings.Contains(msg, "bartender executable not found"):
		return "检查 BarTender 可执行文件路径，或在云打印页手动选择 BarTend.exe。"
	case strings.Contains(msg, "printer"):
		return "检查打印机名称、驱动、默认打印机和打印机在线状态。"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "timeout") || strings.Contains(msg, "no such host"):
		return "检查 Quantix 服务地址、端口、网络连通性和代理 API Key。"
	case stage == "poll_error":
		return "优先检查远程 Quantix 服务是否可访问，以及 PRINT_AGENT_API_KEY 是否匹配。"
	default:
		return ""
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func formatTimeForResult(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}
