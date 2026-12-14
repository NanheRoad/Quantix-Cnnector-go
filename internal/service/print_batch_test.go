package service

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"quantix-connector-go/internal/config"
)

func TestBatchPrintRunsOneScriptInOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake BarTender uses a POSIX shell")
	}
	for _, mode := range []string{"direct", "pull"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "fake-bartender")
			template := filepath.Join(dir, "material.btw")
			logPath := filepath.Join(dir, "calls")
			xmlPath := filepath.Join(dir, "captured.xml")
			t.Setenv("BATCH_TEST_CALLS", logPath)
			t.Setenv("BATCH_TEST_XML", xmlPath)
			if err := os.WriteFile(exe, []byte(`#!/bin/sh
set -eu
printf 'call\n' >> "$BATCH_TEST_CALLS"
cp "${1#/XMLScript=}" "$BATCH_TEST_XML"
`), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(template, nil, 0600); err != nil {
				t.Fatal(err)
			}

			const labelCount = 10
			labels := make([]any, 0, labelCount)
			for i := 1; i <= labelCount; i++ {
				labels = append(labels, map[string]any{
					"sequence":   float64(i),
					"named_data": map[string]any{"barcode": fmt.Sprintf("PK&%02d", i), "品名": "测试物料"},
				})
			}
			payload := map[string]any{"labels": labels}
			var server *httptest.Server
			var reports atomic.Int32
			if mode == "pull" {
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					switch r.URL.Path {
					case "/api/print-jobs/next":
						if body["accept_batch_v1"] != true || body["job_type"] != "bartender" {
							t.Errorf("unexpected claim body: %#v", body)
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
							"id": 1, "job_code": "BATCH", "job_type": BatchPrintJobType, "template_code": "material",
							"created_at": time.Now().UTC().Format(time.RFC3339Nano), "copies": 2, "payload": payload,
						}})
					case "/api/print-jobs/1/success":
						attempt := reports.Add(1)
						result, _ := body["result"].(map[string]any)
						if result["label_count"] != float64(labelCount) {
							t.Errorf("unexpected result: %#v", body)
						}
						if attempt == 1 {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_, _ = w.Write([]byte(`{"success":true}`))
					default:
						t.Errorf("unexpected request: %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
			}
			cfg := config.PrintAgentSettings{
				Enabled: true, ClientID: "test", JobType: "bartender", DefaultPrinterName: "Test Printer",
				BartenderExecutable: exe, TemplateMappings: map[string]string{"material": template},
			}
			if server != nil {
				cfg.ServerURL = server.URL
			}
			svc := NewPrintAgentService(cfg)
			if mode == "direct" {
				job, err := svc.ExecuteDirectJob(context.Background(), DirectPrintJob{
					JobCode: "BATCH", JobType: BatchPrintJobType, TemplateCode: "material", Copies: 2, Payload: payload,
				})
				if err != nil || job.Result["label_count"] != labelCount {
					t.Fatalf("unexpected direct result: %#v, %v", job, err)
				}
			} else {
				claimed, err := svc.pollOnce(context.Background(), svc.CurrentConfig())
				if err != nil || !claimed || reports.Load() != 2 {
					t.Fatalf("claim=%v, reports=%d, error=%v", claimed, reports.Load(), err)
				}
			}
			calls, err := os.ReadFile(logPath)
			if err != nil || string(calls) != "call\n" {
				t.Fatalf("expected one executable invocation, got %q, %v", calls, err)
			}
			raw, err := os.ReadFile(xmlPath)
			if err != nil {
				t.Fatal(err)
			}
			var script struct {
				Commands []struct {
					Printer string `xml:"Print>PrintSetup>Printer"`
					Copies  int    `xml:"Print>PrintSetup>IdenticalCopiesOfLabel"`
					Fields  []struct {
						Name  string `xml:"Name,attr"`
						Value string `xml:"Value"`
					} `xml:"Print>NamedSubString"`
				} `xml:"Command"`
			}
			if err := xml.Unmarshal(raw, &script); err != nil || len(script.Commands) != labelCount {
				t.Fatalf("expected %d valid commands, got %d, %v", labelCount, len(script.Commands), err)
			}
			for i, command := range script.Commands {
				fields := make(map[string]string)
				for _, field := range command.Fields {
					fields[field.Name] = field.Value
				}
				if fields["barcode"] != fmt.Sprintf("PK&%02d", i+1) || fields["品名"] != "测试物料" || command.Printer != "Test Printer" || command.Copies != 2 {
					t.Fatalf("bad command at index %d: %#v", i, command)
				}
			}
		})
	}
}

func TestBatchPrintRejectsOutOfOrderAndNonStringData(t *testing.T) {
	for _, payload := range []map[string]any{
		{"labels": []any{}},
		{"labels": []any{map[string]any{"sequence": 1.0, "named_data": map[string]any{"barcode": "  "}}}},
		{"labels": []any{map[string]any{"sequence": 2.0, "named_data": map[string]any{"barcode": "PK2"}}}},
		{"labels": []any{map[string]any{"sequence": 1.0, "named_data": map[string]any{"barcode": 10.0}}}},
	} {
		if script, _, err := buildBatchBTXML("template.btw", "Test Printer", 1, "BATCH", payload); err == nil || script != "" {
			t.Fatalf("unexpected partial script for %#v: %q, %v", payload, script, err)
		}
	}
}

func TestPrinterSubmissionSerializesSamePrinterAcrossModes(t *testing.T) {
	svc := NewPrintAgentService(config.PrintAgentSettings{MaxConcurrentJobs: 2})
	release, err := svc.acquirePrinter(context.Background(), "Warehouse Printer")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if duplicateRelease, err := svc.acquirePrinter(ctx, "warehouse printer"); err == nil {
		duplicateRelease()
		t.Fatal("second submission entered the same printer slot")
	}
	otherRelease, err := svc.acquirePrinter(context.Background(), "Other Printer")
	if err != nil {
		t.Fatal(err)
	}
	otherRelease()
}

func TestExecutionBudget(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{`{}`, printAgentBatchTimeout}, {`{"execution_timeout_seconds":45}`, 45 * time.Second},
		{`{"execution_timeout_seconds":300}`, printAgentBatchTimeout},
	} {
		var job remotePrintJob
		if err := json.Unmarshal([]byte(tc.raw), &job); err != nil || job.executionTimeout() != tc.want {
			t.Fatalf("%s: %s %v", tc.raw, job.executionTimeout(), err)
		}
	}
}
