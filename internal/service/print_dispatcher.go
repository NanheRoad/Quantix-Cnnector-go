package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"quantix-connector-go/internal/config"
)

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
