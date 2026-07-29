package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quantix-connector-go/internal/config"
)

func TestPollOnceClaimedJobDoesNotFailWhenWorkerContextCanceled(t *testing.T) {
	claimed := make(chan struct{})
	var failedMessage string
	failed := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/print-jobs/next":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"id":            7,
					"job_code":      "JOB-CONTEXT-CANCEL",
					"template_code": "missing_template",
					"copies":        1,
					"payload":       map[string]any{"name": "sample"},
				},
			})
			close(claimed)
		case "/api/print-jobs/7/failed":
			var body struct {
				ErrorMessage string `json:"error_message"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			failedMessage = body.ErrorMessage
			close(failed)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	svc := NewPrintAgentService(config.PrintAgentSettings{
		Enabled:           true,
		ServerURL:         server.URL,
		ClientID:          "client-a",
		JobType:           "bartender",
		MaxConcurrentJobs: 1,
	})

	svc.execSem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := svc.pollOnce(ctx, svc.CurrentConfig())
		done <- err
	}()

	select {
	case <-claimed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job claim")
	}
	deadline := time.After(2 * time.Second)
	for svc.Status().ActiveJobs == 0 {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for active job")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	<-svc.execSem

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("pollOnce returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pollOnce")
	}

	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed report")
	}
	if strings.Contains(strings.ToLower(failedMessage), "context canceled") {
		t.Fatalf("failed report used worker cancellation as print error: %q", failedMessage)
	}
	if !strings.Contains(failedMessage, "template mapping not found") {
		t.Fatalf("unexpected failed message: %q", failedMessage)
	}

	events := svc.Events(20)
	if len(events) == 0 {
		t.Fatal("expected print agent events")
	}
	hasClaimed := false
	hasFailed := false
	for _, event := range events {
		if event.Stage == "claimed" && event.StageText == "已认领任务" {
			hasClaimed = true
		}
		if event.Stage == "failed" && event.StageText == "打印失败" {
			hasFailed = true
			if event.StatusText != "失败" {
				t.Fatalf("expected Chinese failed status, got %q", event.StatusText)
			}
		}
	}
	if !hasClaimed {
		t.Fatal("expected claimed event with Chinese stage text")
	}
	if !hasFailed {
		t.Fatal("expected failed event with Chinese stage text")
	}
}

func TestPollOnceSkipsJobsCreatedBeforeStartup(t *testing.T) {
	var failedMessage string
	failed := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/print-jobs/next":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"id":            8,
					"job_code":      "JOB-OLD",
					"template_code": "will_not_execute",
					"created_at":    time.Now().Add(-2 * time.Hour).Format(time.RFC3339Nano),
					"copies":        1,
					"payload":       map[string]any{"name": "old"},
				},
			})
		case "/api/print-jobs/8/failed":
			var body struct {
				ErrorMessage string `json:"error_message"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			failedMessage = body.ErrorMessage
			close(failed)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	svc := NewPrintAgentService(config.PrintAgentSettings{
		Enabled:           true,
		ServerURL:         server.URL,
		ClientID:          "client-a",
		JobType:           "bartender",
		MaxConcurrentJobs: 1,
	})

	claimed, err := svc.pollOnce(context.Background(), svc.CurrentConfig())
	if err != nil {
		t.Fatalf("pollOnce returned error: %v", err)
	}
	if !claimed {
		t.Fatal("expected old job to be claimed then skipped")
	}
	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed report")
	}
	if !strings.Contains(failedMessage, "跳过旧任务") {
		t.Fatalf("expected skipped old job message, got %q", failedMessage)
	}
	jobs := svc.Jobs(1)
	if len(jobs) != 1 || jobs[0].Status != "skipped" {
		t.Fatalf("expected skipped job history, got %#v", jobs)
	}
	for _, event := range svc.Events(20) {
		if event.Stage == "executing" {
			t.Fatalf("old job should not execute BarTender, got event %#v", event)
		}
	}
	status := svc.Status()
	if status.SkippedCount != 1 {
		t.Fatalf("expected skipped count 1, got %d", status.SkippedCount)
	}
}
