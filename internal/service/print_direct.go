package service

import (
	"context"
	"fmt"
	"strings"
	"time"
)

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
