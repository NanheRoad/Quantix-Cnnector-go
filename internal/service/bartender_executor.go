package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"quantix-connector-go/internal/config"
)

var defaultBarTenderExecutableCandidates = []string{
	`C:\Program Files\Seagull\BarTender 2022\BarTend.exe`,
	`C:\Program Files\Seagull\BarTender Suite\BarTend.exe`,
	`C:\Program Files (x86)\Seagull\BarTender 2022\BarTend.exe`,
	`C:\Program Files (x86)\Seagull\BarTender Suite\BarTend.exe`,
}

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
