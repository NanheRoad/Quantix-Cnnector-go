package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"quantix-connector-go/internal/config"
	"testing"
	"time"
)

func TestJournalRecovery(t *testing.T) {
	s := isolatedBackupServer(t)
	for _, committed := range []bool{false, true} {
		if e := config.SaveAPIKey("old"); e != nil {
			t.Fatal(e)
		}
		token, e := beginImport(s.db)
		if e != nil {
			t.Fatal(e)
		}
		if e = config.SaveAPIKey("new"); e != nil {
			t.Fatal(e)
		}
		want := "old"
		if committed {
			want = "new"
			if e = s.db.Create(&importCommit{Token: token}).Error; e != nil {
				t.Fatal(e)
			}
		}
		if e = RecoverImport(s.db); e != nil || config.Load().APIKey != want {
			t.Fatal(e, committed)
		}
		if e = RecoverImport(s.db); e != nil {
			t.Fatal(e)
		}
	}
}
func TestHistorySchedule(t *testing.T) {
	s := isolatedBackupServer(t)
	if err := writeAtomic(policyFile, []byte(`{"changes":true,"hours":24}`)); err != nil {
		t.Fatal(err)
	}
	s.scheduledBackup(time.Now())
	s.scheduledBackup(time.Now())
	if len(historyFiles()) != 1 {
		t.Fatal(historyFiles())
	}
	s.scheduledBackup(time.Now().Add(25 * time.Hour))
	if len(historyFiles()) != 2 {
		t.Fatal(historyFiles())
	}
	r := httptest.NewRequest("PUT", "/api/workstation", bytes.NewBufferString(`{"workstation_code":"NEW"}`))
	r.Header.Set("X-API-Key", s.CurrentAPIKey())
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != 200 || len(historyFiles()) != 3 {
		t.Fatal(w.Code, historyFiles())
	}
	for i := 0; i < 10; i++ {
		if e := s.saveSnapshot(); e != nil {
			t.Fatal(e)
		}
	}
	if len(historyFiles()) != 10 {
		t.Fatal(historyFiles())
	}
}
func TestBundledTemplates(t *testing.T) {
	s := isolatedBackupServer(t)
	b, _ := s.snapshot()
	if e := os.WriteFile("A.btw", []byte("sample"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := b.packTemplates(); e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(b)
	var in backup
	if e := json.Unmarshal(raw, &in); e != nil {
		t.Fatal(e)
	}
	if e := in.migrate(); e != nil {
		t.Fatal(e)
	}
	if e := installTemplates(in.Files, in); e != nil {
		t.Fatal(e)
	}
	data, err := os.ReadFile((*in.Mappings)["A"])
	if err != nil || string(data) != "sample" {
		t.Fatal(err)
	}
	in.Version = 1
	if in.migrate() == nil {
		t.Fatal("unexpected attachment accepted")
	}
}
func TestBackupPreflight(t *testing.T) {
	s := isolatedBackupServer(t)
	b, _ := s.snapshot()
	enabled := true
	*b.Protocols = append(*b.Protocols, ProtocolTemplateCreate{Name: "P", ProtocolType: "serial"})
	for _, code := range []string{"A", "B"} {
		*b.Devices = append(*b.Devices, portableDevice{Code: code, Protocol: "P", Enabled: &enabled, Connection: map[string]any{"port": "COM90"}})
	}
	result := s.preflight(context.Background(), b, importRequest{File: backup{Devices: b.Devices}})
	if len(result["warnings"].([]string)) != 3 {
		t.Fatal(result)
	}
}
