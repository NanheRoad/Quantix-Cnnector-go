package service

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"quantix-connector-go/internal/config"
)

var defaultBarTenderExecutableCandidates = []string{
	`C:\Program Files\Seagull\BarTender 2022\BarTend.exe`,
	`C:\Program Files\Seagull\BarTender Suite\BarTend.exe`,
	`C:\Program Files (x86)\Seagull\BarTender 2022\BarTend.exe`,
	`C:\Program Files (x86)\Seagull\BarTender Suite\BarTend.exe`,
}

const (
	BatchPrintJobType         = "bartender_batch_v1"
	printAgentBatchTimeout    = 2 * time.Minute
	printAgentReportTimeout   = 30 * time.Second
	printAgentMaxEventRecords = 120
)

func ListBarTenderExecutableCandidates() []string {
	out := make([]string, 0, len(defaultBarTenderExecutableCandidates))
	seen := map[string]struct{}{}
	for _, candidate := range defaultBarTenderExecutableCandidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		out = append(out, candidate)
	}
	return out
}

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

type DirectPrintJob struct {
	JobCode      string         `json:"job_code"`
	JobType      string         `json:"job_type"`
	TemplateCode string         `json:"template_code"`
	PrinterName  string         `json:"printer_name"`
	Copies       int            `json:"copies"`
	Payload      map[string]any `json:"payload"`
}

type printerSubmission struct {
	slot  chan struct{}
	users int
}

type PrintAgentService struct {
	journal            *gorm.DB
	generation         uint64
	nextSweep          time.Time
	mu                 sync.Mutex
	pollMu             sync.Mutex
	printerSubmissions map[string]*printerSubmission
	cfg                config.PrintAgentSettings
	status             PrintAgentStatus
	history            []PrintAgentJobRecord
	events             []PrintAgentEvent
	started            time.Time
	cancel             context.CancelFunc
	done               chan struct{}
	client             *http.Client
	execSem            chan struct{}
}

func NewPrintAgentService(cfg config.PrintAgentSettings) *PrintAgentService {
	cfg = normalizeAgentCfg(cfg)
	started := time.Now()
	return &PrintAgentService{
		cfg: cfg,
		status: PrintAgentStatus{
			Enabled:        cfg.Enabled,
			ServerURL:      cfg.ServerURL,
			ClientID:       cfg.ClientID,
			JobType:        cfg.JobType,
			WorkerCount:    cfg.MaxConcurrentJobs,
			AgentStartedAt: started,
		},
		started: started,
		client:  &http.Client{Timeout: 30 * time.Second},
		execSem: make(chan struct{}, cfg.MaxConcurrentJobs),
	}
}

func (s *PrintAgentService) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked(ctx, s.cfg)
}

func (s *PrintAgentService) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.generation++
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.status.Running = false
	s.status.ActiveJobs = 0
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *PrintAgentService) UpdateConfig(ctx context.Context, cfg config.PrintAgentSettings) error {
	cfg = normalizeAgentCfg(cfg)
	s.mu.Lock()
	s.generation++
	version := s.generation
	s.cfg = cfg
	s.status.Enabled = cfg.Enabled
	s.status.ServerURL = cfg.ServerURL
	s.status.ClientID = cfg.ClientID
	s.status.JobType = cfg.JobType
	done := s.done
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	start := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.generation != version {
			return
		}
		s.execSem = make(chan struct{}, cfg.MaxConcurrentJobs)
		s.startLocked(context.Background(), cfg)
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			go func() { <-done; start() }()
			return errors.New("配置已保存，等待原任务结束后自动应用，请检查运行状态")
		}
	}
	start()
	return nil
}

func (s *PrintAgentService) startLocked(_ context.Context, cfg config.PrintAgentSettings) {
	if !cfg.Enabled {
		return
	}
	workerCount := 1 // 每个工位只有一个 FIFO 领取器
	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := time.Now()
	s.started = started
	s.cancel = cancel
	s.done = done
	s.status.Running = true
	s.status.WorkerCount = workerCount
	s.status.AgentStartedAt = started
	go func(localCfg config.PrintAgentSettings, workers int) {
		defer close(done)
		var wg sync.WaitGroup
		if s.journal != nil {
			wg.Add(1)
			go func() { defer wg.Done(); s.syncReceipts(loopCtx, localCfg) }()
		}
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.loop(loopCtx, localCfg)
			}()
		}
		wg.Wait()
		s.mu.Lock()
		if s.done == done {
			s.status.Running = false
			s.status.ActiveJobs = 0
		}
		s.mu.Unlock()
	}(cfg, workerCount)
}

func (s *PrintAgentService) CurrentConfig() config.PrintAgentSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clonePrintAgentConfig(s.cfg)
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

func (s *PrintAgentService) TriggerPoll() error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if !cfg.Enabled {
		return fmt.Errorf("print agent is disabled")
	}
	_, err := s.pollOnce(context.Background(), cfg)
	if isContextCanceledErr(err) {
		return nil
	}
	return err
}

func (s *PrintAgentService) ExecuteDirectJob(ctx context.Context, req DirectPrintJob) (PrintAgentJobRecord, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if strings.TrimSpace(req.TemplateCode) == "" {
		return PrintAgentJobRecord{}, fmt.Errorf("template_code is required")
	}
	jobType := strings.TrimSpace(req.JobType)
	if jobType == "" {
		jobType = cfg.JobType
	}
	if jobType == "" {
		jobType = "bartender"
	}
	jobType = strings.ToLower(jobType)
	if jobType != "bartender" && jobType != BatchPrintJobType {
		return PrintAgentJobRecord{}, fmt.Errorf("unsupported job_type: %s", jobType)
	}
	jobCode := strings.TrimSpace(req.JobCode)
	if jobCode == "" {
		jobCode = fmt.Sprintf("DIRECT-%s", time.Now().UTC().Format("20060102-150405.000000"))
	}
	payload := req.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	task := &remotePrintJob{
		JobType:      jobType,
		JobCode:      jobCode,
		TemplateCode: strings.TrimSpace(req.TemplateCode),
		PrinterName:  strings.TrimSpace(req.PrinterName),
		Copies:       req.Copies,
		Payload:      payload,
	}
	s.mu.Lock()
	s.status.CurrentJobCode = task.JobCode
	s.status.CurrentStage = "direct_received"
	s.status.CurrentStageText = printAgentStageText("direct_received")
	s.status.ActiveJobs++
	s.pushEventLocked(PrintAgentEvent{
		Mode:         "direct",
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "direct_received",
		Status:       "ok",
		Message:      "收到远程直连打印请求",
	})
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.status.ActiveJobs > 0 {
			s.status.ActiveJobs--
		}
		if strings.TrimSpace(s.status.CurrentJobCode) == strings.TrimSpace(task.JobCode) {
			s.status.CurrentJobCode = ""
		}
		s.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return PrintAgentJobRecord{}, ctx.Err()
	default:
	}
	printStarted := time.Now()
	result, execErr := s.executeOnce(ctx, task, cfg, "direct")
	printDuration := time.Since(printStarted).Milliseconds()
	record := PrintAgentJobRecord{
		Time:         time.Now(),
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Result:       result,
	}
	if execErr != nil {
		record.Status = "failed"
		record.Message = execErr.Error()
		s.pushHistory(record)
		s.mu.Lock()
		s.status.FailedCount++
		s.status.LastErrorAt = time.Now()
		s.status.LastError = execErr.Error()
		s.status.LastPrintDurationMS = printDuration
		s.status.ConsecutiveFailures++
		s.status.CurrentStage = "failed"
		s.status.CurrentStageText = printAgentStageText("failed")
		s.pushEventLocked(PrintAgentEvent{
			Mode:         "direct",
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Stage:        "failed",
			Status:       "failed",
			Message:      execErr.Error(),
			DurationMS:   printDuration,
		})
		s.mu.Unlock()
		return record, execErr
	}
	record.Status = "success"
	record.Message = "print submitted"
	s.pushHistory(record)
	s.mu.Lock()
	s.status.SuccessCount++
	s.status.LastSuccessAt = time.Now()
	s.status.LastPrintDurationMS = printDuration
	s.status.LastError = ""
	s.status.ConsecutiveFailures = 0
	s.status.CurrentStage = "success"
	s.status.CurrentStageText = printAgentStageText("success")
	s.pushEventLocked(PrintAgentEvent{
		Mode:         "direct",
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "success",
		Status:       "ok",
		Message:      "已提交至打印机",
		DurationMS:   printDuration,
	})
	s.mu.Unlock()
	return record, nil
}

func (s *PrintAgentService) loop(ctx context.Context, cfg config.PrintAgentSettings) {
	interval := time.Duration(cfg.PollIntervalMS) * time.Millisecond
	if interval < 500*time.Millisecond {
		interval = 500 * time.Millisecond
	}
	var busyUntil time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		claimed, err := s.pollOnce(ctx, cfg)
		if err != nil {
			if isContextCanceledErr(err) {
				return
			}
			s.setError(err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
				continue
			}
		}
		if claimed {
			busyUntil = time.Now().Add(15 * time.Second)
			continue
		}
		idleSleep := interval
		if time.Now().Before(busyUntil) {
			idleSleep = 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(idleSleep):
		}
	}
}

type printAgentSkipDecision struct {
	Skip    bool
	Stage   string
	Message string
	Result  map[string]any
}

func (s *PrintAgentService) shouldSkipPulledTask(task *remotePrintJob, cfg config.PrintAgentSettings) printAgentSkipDecision {
	started := s.agentStartedAt()
	now := time.Now()
	result := map[string]any{
		"job_code":                  task.JobCode,
		"created_at":                formatTimeForResult(task.CreatedAt),
		"agent_started_at":          formatTimeForResult(started),
		"skip_jobs_before_startup":  boolPtrValue(cfg.SkipJobsBeforeStartup, true),
		"max_job_age_minutes":       intPtrValue(cfg.MaxJobAgeMinutes, 30),
		"missing_created_at_policy": strings.TrimSpace(cfg.MissingCreatedAtPolicy),
	}
	if task.CreatedAt.IsZero() {
		if strings.EqualFold(strings.TrimSpace(cfg.MissingCreatedAtPolicy), "skip") {
			return printAgentSkipDecision{
				Skip:    true,
				Stage:   "skipped_missing_created_at",
				Message: "跳过无创建时间任务：任务未携带 created_at/create_time，未执行打印",
				Result:  result,
			}
		}
		return printAgentSkipDecision{}
	}
	if boolPtrValue(cfg.SkipJobsBeforeStartup, true) && !started.IsZero() && task.CreatedAt.Before(started) {
		return printAgentSkipDecision{
			Skip:    true,
			Stage:   "skipped_old",
			Message: fmt.Sprintf("跳过旧任务：任务创建时间 %s 早于本机云打印启动时间 %s，未执行打印", formatTimeForResult(task.CreatedAt), formatTimeForResult(started)),
			Result:  result,
		}
	}
	maxAgeMinutes := intPtrValue(cfg.MaxJobAgeMinutes, 30)
	if maxAgeMinutes > 0 {
		cutoff := now.Add(-time.Duration(maxAgeMinutes) * time.Minute)
		if task.CreatedAt.Before(cutoff) {
			return printAgentSkipDecision{
				Skip:    true,
				Stage:   "skipped_expired",
				Message: fmt.Sprintf("跳过过期任务：任务创建时间 %s 已超过最大任务年龄 %d 分钟，未执行打印", formatTimeForResult(task.CreatedAt), maxAgeMinutes),
				Result:  result,
			}
		}
	}
	return printAgentSkipDecision{}
}

func (s *PrintAgentService) pollOnce(ctx context.Context, cfg config.PrintAgentSettings) (bool, error) {
	// The manual poll button and background poller share one FIFO consumer.
	if !s.pollMu.TryLock() {
		return false, nil
	}
	defer s.pollMu.Unlock()
	pollStarted := time.Now()
	s.mu.Lock()
	s.status.LastPollAt = pollStarted
	s.status.CurrentStage = "polling"
	s.status.CurrentStageText = printAgentStageText("polling")
	s.status.LastPollMessage = "正在向云端拉取任务"
	s.mu.Unlock()
	task, err := s.claimNextJob(ctx, cfg)
	pollDuration := time.Since(pollStarted).Milliseconds()
	if err != nil {
		s.mu.Lock()
		s.status.LastPollDurationMS = pollDuration
		s.status.LastPollMessage = err.Error()
		s.status.LastErrorAt = time.Now()
		s.status.LastError = err.Error()
		s.status.ConsecutiveFailures++
		s.status.CurrentStage = "poll_error"
		s.status.CurrentStageText = printAgentStageText("poll_error")
		s.pushEventLocked(PrintAgentEvent{
			Mode:       "pull",
			Stage:      "poll_error",
			Status:     "failed",
			Message:    err.Error(),
			DurationMS: pollDuration,
		})
		s.mu.Unlock()
		return false, err
	}
	if task == nil {
		s.mu.Lock()
		s.status.LastPollDurationMS = pollDuration
		s.status.LastPollMessage = "云端暂无待打印任务"
		if s.status.ActiveJobs == 0 {
			s.status.CurrentStage = "no_job"
			s.status.CurrentStageText = printAgentStageText("no_job")
		}
		s.mu.Unlock()
		return false, nil
	}
	s.mu.Lock()
	s.status.ClaimedCount++
	s.status.LastClaimAt = time.Now()
	s.status.LastPollDurationMS = pollDuration
	s.status.LastPollMessage = "已从云端认领任务"
	s.status.CurrentJobCode = task.JobCode
	s.status.CurrentStage = "claimed"
	s.status.CurrentStageText = printAgentStageText("claimed")
	s.status.ActiveJobs++
	s.pushEventLocked(PrintAgentEvent{
		Mode:         "pull",
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "claimed",
		Status:       "ok",
		Message:      "已从云端认领任务",
		DurationMS:   pollDuration,
	})
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.status.ActiveJobs > 0 {
			s.status.ActiveJobs--
		}
		if strings.TrimSpace(s.status.CurrentJobCode) == strings.TrimSpace(task.JobCode) {
			s.status.CurrentJobCode = ""
		}
		s.mu.Unlock()
	}()
	if decision := s.shouldSkipPulledTask(task, cfg); decision.Skip {
		reportCtx, cancel := context.WithTimeout(context.Background(), printAgentReportTimeout)
		reportStarted := time.Now()
		reportErr := s.reportFailed(reportCtx, cfg, task, decision.Message, decision.Result)
		reportDuration := time.Since(reportStarted).Milliseconds()
		cancel()
		s.pushHistory(PrintAgentJobRecord{
			Time:         time.Now(),
			JobID:        task.ID,
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Status:       "skipped",
			Message:      decision.Message,
			Result:       decision.Result,
		})
		s.mu.Lock()
		s.status.SkippedCount++
		s.status.LastReportDurationMS = reportDuration
		s.status.CurrentStage = decision.Stage
		s.status.CurrentStageText = printAgentStageText(decision.Stage)
		s.status.LastPollMessage = decision.Message
		if reportErr != nil {
			s.status.LastErrorAt = time.Now()
			s.status.LastError = reportErr.Error()
			s.status.ConsecutiveFailures++
		} else {
			s.status.LastError = ""
		}
		s.pushEventLocked(PrintAgentEvent{
			Mode:         "pull",
			JobID:        task.ID,
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Stage:        decision.Stage,
			Status:       "skipped",
			Message:      decision.Message,
			DurationMS:   reportDuration,
			Detail: map[string]any{
				"report_duration_ms": reportDuration,
				"report_error":       errorString(reportErr),
				"created_at":         formatTimeForResult(task.CreatedAt),
			},
		})
		s.mu.Unlock()
		return true, nil
	}
	jobCtx := context.Background()
	printStarted := time.Now()
	result, execErr := s.executeOnce(jobCtx, task, cfg, "pull")
	printDuration := time.Since(printStarted).Milliseconds()
	if execErr != nil {
		reportCtx, cancel := context.WithTimeout(context.Background(), printAgentReportTimeout)
		s.mu.Lock()
		s.status.CurrentStage = "reporting"
		s.status.CurrentStageText = printAgentStageText("reporting")
		s.pushEventLocked(PrintAgentEvent{
			Mode:         "pull",
			JobID:        task.ID,
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Stage:        "reporting",
			Status:       "running",
			Message:      "正在回传打印失败结果",
		})
		s.mu.Unlock()
		reportStarted := time.Now()
		reportErr := s.reportFailed(reportCtx, cfg, task, execErr.Error(), result)
		reportDuration := time.Since(reportStarted).Milliseconds()
		cancel()
		s.pushHistory(PrintAgentJobRecord{
			Time:         time.Now(),
			JobID:        task.ID,
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Status:       historyState("failed", reportErr),
			Message:      historyMessage(execErr.Error(), reportErr),
			Result:       result,
		})
		s.mu.Lock()
		s.status.FailedCount++
		s.status.LastErrorAt = time.Now()
		s.status.LastError = execErr.Error()
		s.status.LastPrintDurationMS = printDuration
		s.status.LastReportDurationMS = reportDuration
		s.status.ConsecutiveFailures++
		s.status.CurrentStage = "failed"
		s.status.CurrentStageText = printAgentStageText("failed")
		s.pushEventLocked(PrintAgentEvent{
			Mode:         "pull",
			JobID:        task.ID,
			JobCode:      task.JobCode,
			TemplateCode: task.TemplateCode,
			PrinterName:  task.PrinterName,
			Stage:        "failed",
			Status:       "failed",
			Message:      execErr.Error(),
			DurationMS:   printDuration,
			Detail: map[string]any{
				"report_duration_ms": reportDuration,
				"report_error":       errorString(reportErr),
			},
		})
		s.mu.Unlock()
		return true, nil
	}
	reportCtx, cancel := context.WithTimeout(context.Background(), printAgentReportTimeout)
	s.mu.Lock()
	s.status.CurrentStage = "reporting"
	s.status.CurrentStageText = printAgentStageText("reporting")
	s.pushEventLocked(PrintAgentEvent{
		Mode:         "pull",
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "reporting",
		Status:       "running",
		Message:      "正在回传打印成功结果",
	})
	s.mu.Unlock()
	reportStarted := time.Now()
	err = s.reportSuccess(reportCtx, cfg, task, result)
	reportDuration := time.Since(reportStarted).Milliseconds()
	cancel()
	if err != nil {
		s.setError(err)
	}
	s.pushHistory(PrintAgentJobRecord{
		Time:         time.Now(),
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Status:       historyState("success", err),
		Message:      historyMessage("已提交至打印机", err),
		Result:       result,
	})
	s.mu.Lock()
	s.status.SuccessCount++
	s.status.LastSuccessAt = time.Now()
	s.status.LastPrintDurationMS = printDuration
	s.status.LastReportDurationMS = reportDuration
	if err == nil {
		s.status.LastError = ""
		s.status.ConsecutiveFailures = 0
		s.status.CurrentStage = "success"
		s.status.CurrentStageText = printAgentStageText("success")
	} else {
		s.status.LastError = err.Error()
		s.status.LastErrorAt = time.Now()
		s.status.ConsecutiveFailures++
		s.status.CurrentStage = "sync_pending"
		s.status.CurrentStageText = "已执行，等待补传结果"
	}
	status := "ok"
	message := "已提交至打印机，已回传云端"
	if err != nil {
		status = "failed"
		message = "已提交至打印机，等待补传结果 " + err.Error()
	}
	s.pushEventLocked(PrintAgentEvent{
		Mode:         "pull",
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "success",
		Status:       status,
		Message:      message,
		DurationMS:   printDuration,
		Detail: map[string]any{
			"report_duration_ms": reportDuration,
			"report_error":       errorString(err),
		},
	})
	s.mu.Unlock()
	return true, nil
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

func parseRemoteJobTime(raw json.RawMessage) (time.Time, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return time.Time{}, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return parseRemoteJobTimeText(s)
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		if i, err := n.Int64(); err == nil {
			if i > 1_000_000_000_000 {
				return time.UnixMilli(i), true
			}
			if i > 0 {
				return time.Unix(i, 0), true
			}
		}
	}
	return parseRemoteJobTimeText(text)
}

func parseRemoteJobTimeText(text string) (time.Time, bool) {
	text = strings.Trim(strings.TrimSpace(text), `"`)
	if text == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006/01/02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, text); err == nil {
			return t, true
		}
		if t, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type remotePrintJob struct {
	JobType      string         `json:"job_type"`
	ID           int            `json:"id"`
	JobCode      string         `json:"job_code"`
	TemplateCode string         `json:"template_code"`
	PrinterName  string         `json:"printer_name"`
	Copies       int            `json:"copies"`
	CreatedAt    time.Time      `json:"created_at"`
	Payload      map[string]any `json:"payload"`
}

func (j *remotePrintJob) UnmarshalJSON(data []byte) error {
	var raw struct {
		JobType       string          `json:"job_type"`
		ID            int             `json:"id"`
		JobCode       string          `json:"job_code"`
		TemplateCode  string          `json:"template_code"`
		PrinterName   string          `json:"printer_name"`
		Copies        int             `json:"copies"`
		Payload       map[string]any  `json:"payload"`
		CreatedAt     json.RawMessage `json:"created_at"`
		CreateTime    json.RawMessage `json:"create_time"`
		CreatedAtAlt  json.RawMessage `json:"createdAt"`
		CreateTimeAlt json.RawMessage `json:"createTime"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	j.JobType = raw.JobType
	j.ID = raw.ID
	j.JobCode = raw.JobCode
	j.TemplateCode = raw.TemplateCode
	j.PrinterName = raw.PrinterName
	j.Copies = raw.Copies
	j.Payload = raw.Payload
	for _, candidate := range []json.RawMessage{raw.CreatedAt, raw.CreateTime, raw.CreatedAtAlt, raw.CreateTimeAlt} {
		if t, ok := parseRemoteJobTime(candidate); ok {
			j.CreatedAt = t
			break
		}
	}
	return nil
}

func (s *PrintAgentService) claimNextJob(ctx context.Context, cfg config.PrintAgentSettings) (*remotePrintJob, error) {
	body := map[string]any{
		"client_id": cfg.ClientID,
		"job_type":  cfg.JobType,
	}
	if cfg.JobType == "bartender" {
		body["accept_batch_v1"] = true
	}
	// 该接口立即返回。清理过期任务每十秒一次，空闲领取只读。
	sweep := time.Now().After(s.nextSweep)
	body["perform_reclaim"] = sweep
	if sweep {
		s.nextSweep = time.Now().Add(10 * time.Second)
	}
	var resp struct {
		Success bool            `json:"success"`
		Message string          `json:"message"`
		Data    *remotePrintJob `json:"data"`
	}
	if err := s.doJSON(ctx, cfg, http.MethodPost, cfg.ServerURL+"/api/print-jobs/next", body, &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, errors.New(resp.Message)
	}
	return resp.Data, nil
}

func (s *PrintAgentService) reportSuccess(ctx context.Context, cfg config.PrintAgentSettings, task *remotePrintJob, result map[string]any) error {
	return s.reportJobResult(ctx, cfg, task, "success", map[string]any{
		"client_id": cfg.ClientID,
		"result":    result,
	})
}

func (s *PrintAgentService) reportFailed(ctx context.Context, cfg config.PrintAgentSettings, task *remotePrintJob, message string, result map[string]any) error {
	return s.reportJobResult(ctx, cfg, task, "failed", map[string]any{
		"client_id":     cfg.ClientID,
		"error_message": message,
		"result":        result,
	})
}

func (s *PrintAgentService) reportJobResult(ctx context.Context, cfg config.PrintAgentSettings, task *remotePrintJob, status string, body map[string]any) error {
	endpoint := fmt.Sprintf("%s/api/print-jobs/%d/%s", cfg.ServerURL, task.ID, status)

	report := func() error {
		timeout := 10 * time.Second
		if s.journal != nil && body["result"] != nil {
			timeout = 2 * time.Second
		} // 已落盘的回执可在后台继续补传
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var resp struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		if err := s.doJSON(attemptCtx, cfg, http.MethodPost, endpoint, body, &resp); err != nil {
			return err
		}
		if !resp.Success {
			return fmt.Errorf("Quantix 未确认打印结果: %s", resp.Message)
		}
		return s.acknowledge(cfg, task)
	}
	err := report()
	if err == nil {
		return nil
	}
	// The printer may already have received the batch.
	select {
	case <-ctx.Done():
		return err
	case <-time.After(500 * time.Millisecond):
		return report()
	}
}

func (s *PrintAgentService) doJSON(ctx context.Context, cfg config.PrintAgentSettings, method, url string, payload any, out any) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Print-Agent-Key", cfg.AgentAPIKey)
	resp, err := s.client.Do(req)
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if strings.Contains(strings.ToLower(msg), "eof") && !serverURLHasExplicitPort(cfg.ServerURL) {
			return fmt.Errorf("%s (hint: Quantix 服务地址可能缺少端口，请尝试 http://<host>:8050)", msg)
		}
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func serverURLHasExplicitPort(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSpace(u.Host)
	if host == "" {
		return false
	}
	if strings.Contains(host, "]") {
		return strings.Contains(host, "]:")
	}
	parts := strings.Split(host, ":")
	return len(parts) >= 2
}

func isContextCanceledErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(msg, "context canceled")
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func boolPtrValue(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

func intPtrValue(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

func cloneBoolPtr(v *bool, fallback bool) *bool {
	out := boolPtrValue(v, fallback)
	return &out
}

func cloneIntPtr(v *int, fallback int) *int {
	out := intPtrValue(v, fallback)
	return &out
}

func formatTimeForResult(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

func (s *PrintAgentService) executeTask(ctx context.Context, task *remotePrintJob, cfg config.PrintAgentSettings, printerName string) (map[string]any, error) {
	templatePath := strings.TrimSpace(cfg.TemplateMappings[task.TemplateCode])
	if templatePath == "" {
		return map[string]any{"template_code": task.TemplateCode}, fmt.Errorf("template mapping not found: %s", task.TemplateCode)
	}
	absTemplate, err := filepath.Abs(templatePath)
	if err == nil {
		templatePath = absTemplate
	}
	if _, err := os.Stat(templatePath); err != nil {
		return map[string]any{"template_path": templatePath}, fmt.Errorf("template not found: %s", templatePath)
	}
	exePath, err := resolveBarTenderExecutable(cfg.BartenderExecutable)
	if err != nil {
		return map[string]any{"template_path": templatePath}, err
	}
	copies := task.Copies
	if copies <= 0 {
		copies = 1
	}
	var xmlContent string
	labelCount := 1
	if task.JobType == BatchPrintJobType {
		xmlContent, labelCount, err = buildBatchBTXML(templatePath, printerName, copies, task.JobCode, task.Payload)
	} else {
		xmlContent, err = buildBTXML(templatePath, printerName, copies, task.JobCode, task.Payload)
	}
	if err != nil {
		return map[string]any{"template_path": templatePath}, err
	}
	tempFile, err := os.CreateTemp("", "quantix-bartender-*.btxml")
	if err != nil {
		return map[string]any{"template_path": templatePath}, err
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)
	if _, err := tempFile.WriteString(xmlContent); err != nil {
		_ = tempFile.Close()
		return map[string]any{"template_path": templatePath}, err
	}
	_ = tempFile.Close()

	cmd := exec.CommandContext(ctx, exePath, "/XMLScript="+tempPath, "/X")
	cmd.WaitDelay = 2 * time.Second
	started := time.Now()
	output, err := cmd.CombinedOutput()
	result := map[string]any{
		"template_path":         templatePath,
		"bartender_duration_ms": time.Since(started).Milliseconds(),
		"printer_name":          printerName,
		"copies":                copies,
		"label_count":           labelCount,
		"btxml_file":            tempPath,
		"bartender_exe":         exePath,
		"output":                strings.TrimSpace(string(output)),
	}
	if err != nil {
		result["exec_error"] = err.Error()
		result["unconfirmed"] = true
		return result, fmt.Errorf("打印未确认，请核对已出纸标签后再补打: %w", err)
	}
	return result, nil
}

func (s *PrintAgentService) executeTaskLimited(ctx context.Context, task *remotePrintJob, cfg config.PrintAgentSettings, mode string) (map[string]any, error) {
	queueStarted := time.Now()
	s.mu.Lock()
	s.status.CurrentStage = "queued"
	s.status.CurrentStageText = printAgentStageText("queued")
	s.pushEventLocked(PrintAgentEvent{
		Mode:         mode,
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "queued",
		Status:       "waiting",
		Message:      "等待本机打印并发槽",
	})
	s.mu.Unlock()
	printerName := strings.TrimSpace(task.PrinterName)
	if printerName == "" {
		printerName = cfg.DefaultPrinterName
	}
	release, err := s.acquirePrinter(ctx, printerName)
	if err != nil {
		return map[string]any{"job_code": task.JobCode}, err
	}
	defer release()
	sem := s.currentExecSem(cfg)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return map[string]any{"job_code": task.JobCode}, ctx.Err()
	}
	waitDuration := time.Since(queueStarted).Milliseconds()
	s.mu.Lock()
	s.status.CurrentStage = "executing"
	s.status.CurrentStageText = printAgentStageText("executing")
	s.pushEventLocked(PrintAgentEvent{
		Mode:         mode,
		JobID:        task.ID,
		JobCode:      task.JobCode,
		TemplateCode: task.TemplateCode,
		PrinterName:  task.PrinterName,
		Stage:        "executing",
		Status:       "running",
		Message:      "开始调用 BarTender 执行打印",
		DurationMS:   waitDuration,
	})
	s.mu.Unlock()
	result, err := s.executeTask(ctx, task, cfg, printerName)
	if result != nil {
		result["queue_duration_ms"] = waitDuration
	}
	return result, err
}

// Only one process at a time submits work to a given printer, including direct tests.
func (s *PrintAgentService) acquirePrinter(ctx context.Context, name string) (func(), error) {
	key := strings.ToLower(name)
	s.mu.Lock()
	if s.printerSubmissions == nil {
		s.printerSubmissions = make(map[string]*printerSubmission)
	}
	entry := s.printerSubmissions[key]
	if entry == nil {
		entry = &printerSubmission{slot: make(chan struct{}, 1)}
		s.printerSubmissions[key] = entry
	}
	entry.users++
	s.mu.Unlock()

	drop := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.users--
		if entry.users == 0 {
			delete(s.printerSubmissions, key)
		}
	}
	select {
	case entry.slot <- struct{}{}:
		return func() {
			<-entry.slot
			drop()
		}, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

func (s *PrintAgentService) currentExecSem(cfg config.PrintAgentSettings) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.execSem == nil {
		limit := cfg.MaxConcurrentJobs
		if limit <= 0 {
			limit = 1
		}
		s.execSem = make(chan struct{}, limit)
	}
	return s.execSem
}

func normalizeAgentCfg(cfg config.PrintAgentSettings) config.PrintAgentSettings {
	out := config.PrintAgentSettings{
		Enabled:                cfg.Enabled,
		ServerURL:              strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/"),
		AgentAPIKey:            strings.TrimSpace(cfg.AgentAPIKey),
		ClientID:               strings.TrimSpace(cfg.ClientID),
		JobType:                strings.TrimSpace(cfg.JobType),
		DefaultPrinterName:     strings.TrimSpace(cfg.DefaultPrinterName),
		BartenderExecutable:    strings.TrimSpace(cfg.BartenderExecutable),
		PollIntervalMS:         cfg.PollIntervalMS,
		LongPollMS:             cfg.LongPollMS,
		MaxConcurrentJobs:      cfg.MaxConcurrentJobs,
		SkipJobsBeforeStartup:  cloneBoolPtr(cfg.SkipJobsBeforeStartup, true),
		MaxJobAgeMinutes:       cloneIntPtr(cfg.MaxJobAgeMinutes, 30),
		MissingCreatedAtPolicy: strings.TrimSpace(cfg.MissingCreatedAtPolicy),
		TemplateMappings:       cloneStringMap(cfg.TemplateMappings),
	}
	if out.PollIntervalMS <= 0 {
		out.PollIntervalMS = 2000
	}
	if out.LongPollMS <= 0 {
		out.LongPollMS = 15000
	}
	if out.MaxConcurrentJobs <= 0 {
		out.MaxConcurrentJobs = 1
	}
	if out.MaxConcurrentJobs > 8 {
		out.MaxConcurrentJobs = 8
	}
	maxAge := intPtrValue(out.MaxJobAgeMinutes, 30)
	if maxAge < 0 {
		maxAge = 0
	}
	if maxAge > 1440 {
		maxAge = 1440
	}
	out.MaxJobAgeMinutes = &maxAge
	out.MissingCreatedAtPolicy = strings.ToLower(strings.TrimSpace(out.MissingCreatedAtPolicy))
	if out.MissingCreatedAtPolicy != "skip" {
		out.MissingCreatedAtPolicy = "print"
	}
	return out
}

func clonePrintAgentConfig(cfg config.PrintAgentSettings) config.PrintAgentSettings {
	return normalizeAgentCfg(cfg)
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func resolveBarTenderExecutable(explicit string) (string, error) {
	candidates := []string{}
	if strings.TrimSpace(explicit) != "" {
		candidates = append(candidates, strings.TrimSpace(explicit))
	}
	candidates = append(candidates, defaultBarTenderExecutableCandidates...)
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("BarTender executable not found")
}

func buildBTXML(templatePath, printerName string, copies int, jobCode string, payload map[string]any) (string, error) {
	var b strings.Builder
	writeBTXMLHeader(&b)
	writeBTXMLCommand(&b, templatePath, printerName, copies, jobCode, payload)
	b.WriteString("</XMLScript>\n")
	return b.String(), nil
}

func buildBatchBTXML(templatePath, printerName string, copies int, jobCode string, payload map[string]any) (string, int, error) {
	raw, ok := payload["labels"].([]any)
	if !ok || len(raw) == 0 {
		return "", 0, errors.New("payload.labels 必须是非空数组")
	}
	var b strings.Builder
	writeBTXMLHeader(&b)
	for i, entry := range raw {
		label, _ := entry.(map[string]any)
		sequence, _ := label["sequence"].(float64)
		if sequence != float64(i+1) {
			return "", 0, fmt.Errorf("第 %d 条标签的 sequence 必须为 %d", i+1, i+1)
		}
		namedData, _ := label["named_data"].(map[string]any)
		if len(namedData) == 0 {
			return "", 0, fmt.Errorf("第 %d 条标签的 named_data 必须是非空对象", i+1)
		}
		if barcode, ok := namedData["barcode"].(string); ok && strings.TrimSpace(barcode) == "" {
			return "", 0, fmt.Errorf("第 %d 条标签缺少包装码", i+1)
		}
		for name, value := range namedData {
			if _, ok := value.(string); !ok || strings.TrimSpace(name) == "" {
				return "", 0, fmt.Errorf("第 %d 条标签的 named_data 必须由非空字段名和字符串值组成", i+1)
			}
		}
		writeBTXMLCommand(&b, templatePath, printerName, copies, fmt.Sprintf("%s-%04d", jobCode, i+1), namedData)
	}
	b.WriteString("</XMLScript>\n")
	return b.String(), len(raw), nil
}

func writeBTXMLHeader(b *strings.Builder) {
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n")
	b.WriteString("<XMLScript Version=\"2.0\">\n")
}

func writeBTXMLCommand(b *strings.Builder, templatePath, printerName string, copies int, jobCode string, payload map[string]any) {
	b.WriteString("  <Command Name=\"")
	b.WriteString(xmlEscape(jobCode))
	b.WriteString("\">\n")
	b.WriteString("    <Print>\n")
	b.WriteString("      <Format>")
	b.WriteString(xmlEscape(templatePath))
	b.WriteString("</Format>\n")
	b.WriteString("      <PrintSetup>\n")
	if strings.TrimSpace(printerName) != "" {
		b.WriteString("        <Printer>")
		b.WriteString(xmlEscape(printerName))
		b.WriteString("</Printer>\n")
	}
	if copies <= 0 {
		copies = 1
	}
	b.WriteString(fmt.Sprintf("        <IdenticalCopiesOfLabel>%d</IdenticalCopiesOfLabel>\n", copies))
	b.WriteString("      </PrintSetup>\n")
	for key, value := range payload {
		b.WriteString("      <NamedSubString Name=\"")
		b.WriteString(xmlEscape(strings.TrimSpace(key)))
		b.WriteString("\">\n")
		b.WriteString("        <Value>")
		b.WriteString(xmlEscape(fmt.Sprintf("%v", value)))
		b.WriteString("</Value>\n")
		b.WriteString("      </NamedSubString>\n")
	}
	b.WriteString("    </Print>\n")
	b.WriteString("  </Command>\n")
}

func xmlEscape(v string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(v))
	return buf.String()
}
