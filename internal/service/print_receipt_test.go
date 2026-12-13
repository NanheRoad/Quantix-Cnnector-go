package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/store"
)

func TestPrintPersistedReceiptRetriesOnlyReport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake BarTender uses a POSIX shell")
	}
	var reports atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/print-jobs/9/success" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		if reports.Add(1) <= 2 {
			w.Write([]byte(`{"success":false}`))
			return
		}
		w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "fake")
	calls := filepath.Join(dir, "calls")
	t.Setenv("TEST_CALLS", calls)
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho X >> \"$TEST_CALLS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(dir, "local.db")))
	if err != nil {
		t.Fatal(err)
	}
	handle, _ := db.DB()
	defer handle.Close()
	if err = db.AutoMigrate(&store.PrintReceipt{}); err != nil {
		t.Fatal(err)
	}
	cfg := config.PrintAgentSettings{Enabled: true, ClientID: "station", ServerURL: srv.URL, DefaultPrinterName: "printer", TemplateMappings: map[string]string{"material": exe}, BartenderExecutable: exe}
	svc := NewPersistentPrintAgent(cfg, db)
	task := &remotePrintJob{ID: 9, JobCode: "code", JobType: "bartender", TemplateCode: "material", Copies: 1, Payload: map[string]any{"barcode": "abc"}}
	ctx := context.Background()
	result, err := svc.executeOnce(ctx, task, cfg, "pull")
	if err != nil {
		t.Fatal(err)
	}
	if svc.reportSuccess(ctx, cfg, task, result) == nil {
		t.Fatal("accepted negative ack")
	}
	svc = NewPersistentPrintAgent(cfg, db)
	if _, err = svc.executeOnce(ctx, task, cfg, "pull"); err != nil {
		t.Fatal(err)
	}
	if err = db.Model(&store.PrintReceipt{}).Where("pending = ?", true).Update("updated_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	svc.retryReceipts(ctx, cfg)
	svc.retryReceipts(ctx, cfg)
	data, _ := os.ReadFile(calls)
	if string(data) != "X\n" || reports.Load() != 3 {
		t.Fatalf("calls=%q reports=%d", data, reports.Load())
	}
	task.Copies = 5
	if _, err = svc.executeOnce(ctx, task, cfg, "pull"); err == nil {
		t.Fatal("idempotency collision")
	}
	var row store.PrintReceipt
	if err = db.First(&row).Error; err != nil || row.Pending {
		t.Fatalf("pending after ack %v %#v", err, row)
	}
}

func TestPrintReloadDrainsThenRestarts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"success":true,"data":null}`)) }))
	defer server.Close()
	cfg := config.PrintAgentSettings{ClientID: "test", Enabled: true, ServerURL: server.URL}
	agent := NewPrintAgentService(cfg)
	draining := make(chan struct{})
	agent.done = draining
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if agent.UpdateConfig(ctx, cfg) == nil {
		t.Fatal("reload should report waiting for active job")
	}
	close(draining)
	defer agent.Shutdown(context.Background())
	until := time.Now().Add(2 * time.Second)
	for !agent.Status().Running && time.Now().Before(until) {
		time.Sleep(time.Millisecond * 10)
	}
	if !agent.Status().Running {
		t.Fatal("did not resume polling")
	}
}
