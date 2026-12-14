package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"quantix-connector-go/internal/config"
)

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
	ExecutionSeconds int            `json:"execution_timeout_seconds"`
	JobType          string         `json:"job_type"`
	ID               int            `json:"id"`
	JobCode          string         `json:"job_code"`
	TemplateCode     string         `json:"template_code"`
	PrinterName      string         `json:"printer_name"`
	Copies           int            `json:"copies"`
	CreatedAt        time.Time      `json:"created_at"`
	Payload          map[string]any `json:"payload"`
}

func (j *remotePrintJob) UnmarshalJSON(data []byte) error {
	var raw struct {
		ExecutionSeconds int             `json:"execution_timeout_seconds"`
		JobType          string          `json:"job_type"`
		ID               int             `json:"id"`
		JobCode          string          `json:"job_code"`
		TemplateCode     string          `json:"template_code"`
		PrinterName      string          `json:"printer_name"`
		Copies           int             `json:"copies"`
		Payload          map[string]any  `json:"payload"`
		CreatedAt        json.RawMessage `json:"created_at"`
		CreateTime       json.RawMessage `json:"create_time"`
		CreatedAtAlt     json.RawMessage `json:"createdAt"`
		CreateTimeAlt    json.RawMessage `json:"createTime"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	j.ExecutionSeconds = raw.ExecutionSeconds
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
