package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/store"
)

func receiptHash(fields ...string) string {
	data, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func receiptScope(cfg config.PrintAgentSettings, mode string) string {
	return receiptHash(cfg.ServerURL, cfg.ClientID, mode)
}

// 旧版服务端及直连沿用本地上限，服务端可缩短执行预算。
func (task *remotePrintJob) executionTimeout() time.Duration {
	if task.ExecutionSeconds > 0 && task.ExecutionSeconds < int(printAgentBatchTimeout/time.Second) {
		return time.Duration(task.ExecutionSeconds) * time.Second
	}
	return printAgentBatchTimeout
}

// 占位必须先于外部进程。崩溃留下的空结果只能人工核对，不能重新执行。
func (s *PrintAgentService) executeOnce(ctx context.Context, task *remotePrintJob, cfg config.PrintAgentSettings, mode string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, task.executionTimeout())
	defer cancel()
	if s.journal == nil {
		return s.executeTaskLimited(ctx, task, cfg, mode)
	}
	if task.JobCode == "" {
		return nil, errors.New("缺少任务号，未执行打印")
	}
	scope := receiptScope(cfg, mode)
	data, err := json.Marshal([]any{task.JobType, task.TemplateCode, task.PrinterName, task.Copies, task.Payload})
	if err != nil {
		return nil, err
	}
	receipt := store.PrintReceipt{Key: receiptHash(scope, task.JobCode), Scope: scope, Digest: receiptHash(string(data)), JobID: task.ID, JobCode: task.JobCode}
	inserted := s.journal.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
	if inserted.Error != nil {
		return nil, fmt.Errorf("无法保存任务号，未执行打印: %w", inserted.Error)
	}
	if inserted.RowsAffected == 0 {
		var old store.PrintReceipt
		unknown := map[string]any{"unconfirmed": true, "job_code": task.JobCode}
		if err := s.journal.Where("receipt_key = ?", receipt.Key).Take(&old).Error; err != nil || old.Outcome == "" || old.Digest != receipt.Digest || old.JobID != task.ID {
			return unknown, errors.New("重复任务或上次执行未确认，请核对已出纸标签")
		}
		var result map[string]any
		if json.Unmarshal([]byte(old.Detail), &result) != nil {
			return unknown, errors.New("历史结果未确认，请核对出纸")
		}
		if old.Outcome == "failed" {
			return result, errors.New(old.Message)
		}
		return result, nil
	}
	result, execErr := s.executeTaskLimited(ctx, task, cfg, mode)
	if result == nil {
		result = map[string]any{}
	}
	result["job_code"] = task.JobCode
	receipt.Outcome = "success"
	if execErr != nil {
		receipt.Outcome = "failed"
		receipt.Message = execErr.Error()
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return map[string]any{"unconfirmed": true}, errors.New("执行回执编码失败，请核对出纸")
	}
	receipt.Detail = string(encoded)
	receipt.Pending = mode == "pull"
	if err := s.journal.Save(&receipt).Error; err != nil {
		return map[string]any{"unconfirmed": true}, errors.New("执行回执保存失败，请核对出纸")
	}
	return result, execErr
}

func (s *PrintAgentService) acknowledge(cfg config.PrintAgentSettings, task *remotePrintJob) error {
	if s.journal == nil {
		return nil
	}
	key := receiptHash(receiptScope(cfg, "pull"), task.JobCode)
	return s.journal.Model(&store.PrintReceipt{}).Where("receipt_key = ? AND job_id = ?", key, task.ID).Update("pending", false).Error
}

// 仅重传已落盘的回执。按工位和服务器隔离，配置切换后不跨站发送。
func (s *PrintAgentService) syncReceipts(ctx context.Context, cfg config.PrintAgentSettings) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.retryReceipts(ctx, cfg)
		}
	}
}
func (s *PrintAgentService) retryReceipts(ctx context.Context, cfg config.PrintAgentSettings) {
	var rows []store.PrintReceipt
	if err := s.journal.Where("scope = ? AND pending = ? AND updated_at < ?", receiptScope(cfg, "pull"), true, time.Now().Add(-printAgentReportTimeout)).Order("updated_at").Limit(20).Find(&rows).Error; err != nil {
		s.setError(err)
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		task := &remotePrintJob{JobCode: row.JobCode, ID: row.JobID}
		var result map[string]any
		if err := json.Unmarshal([]byte(row.Detail), &result); err != nil {
			s.setError(err)
			continue
		}
		var err error
		if row.Outcome == "success" {
			err = s.reportSuccess(ctx, cfg, task, result)
		} else {
			err = s.reportFailed(ctx, cfg, task, row.Message, result)
		}
		if err != nil {
			s.setError(err)
			s.journal.Model(&row).Update("updated_at", time.Now())
			continue
		}
		s.mu.Lock()
		for i := range s.history {
			if s.history[i].JobCode == row.JobCode && s.history[i].Status == "sync_pending" {
				s.history[i].Status = row.Outcome
				s.history[i].Message = "已补传执行结果 " + row.Message
			}
		}
		s.mu.Unlock()
		s.pushEvent(PrintAgentEvent{Mode: "pull", JobCode: row.JobCode, Stage: "reporting", Status: "ok", Message: "已补传执行结果，未重复打印"})
	}
}

// 生产启动时传入 Connector 自己的数据库。
func NewPersistentPrintAgent(cfg config.PrintAgentSettings, db *gorm.DB) *PrintAgentService {
	s := NewPrintAgentService(cfg)
	s.journal = db
	return s
}
