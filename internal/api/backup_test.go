package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/service"
	"quantix-connector-go/internal/store"
	"testing"
)

func isolatedBackupServer(t *testing.T) *Server {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	cfg := config.Load()
	cfg.DBType = "sqlite"
	cfg.DBName = "test.db"
	cfg.APIKey = "local-key"
	cfg.PrintAgent.AgentAPIKey = "agent-secret"
	cfg.PrintAgent.TemplateMappings = map[string]string{"A": "A.btw"}
	db, err := store.OpenDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, _ := db.DB()
	t.Cleanup(func() { conn.Close() })
	return NewServer(cfg, db, service.NewDeviceManager(db, cfg), nil, service.NewPersistentPrintAgent(cfg.PrintAgent, db))
}
func TestBackupRoundTrip(t *testing.T) {
	s := isolatedBackupServer(t)
	router := s.Router()
	post := func(path string, body any, status int) []byte {
		t.Helper()
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/api/config/"+path, bytes.NewReader(data))
		r.Header.Set("X-API-Key", s.CurrentAPIKey())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	full := map[string]bool{"workstation": true, "devices": true, "print_agent": true, "template_mappings": true, "secrets": true}
	file := post("export", full, 200)
	req := map[string]any{"file": json.RawMessage(file), "mode": "merge"}
	var preview struct {
		Revision string
		Changes  []change
	}
	if err := json.Unmarshal(post("import/preview", req, 200), &preview); err != nil {
		t.Fatal(err)
	}
	for _, c := range preview.Changes {
		if c.Action != "相同" {
			t.Fatal(c)
		}
	}
	req["revision"] = preview.Revision
	s.SetWorkstation("CHANGED", "")
	post("import/apply", req, 409)
	var b backup
	json.Unmarshal(file, &b)
	enabled := false
	*b.Protocols = append(*b.Protocols, ProtocolTemplateCreate{Name: "custom", ProtocolType: "mqtt", Template: map[string]any{"v": 42}})
	*b.Devices = append(*b.Devices, portableDevice{"D1", "Scale", "weight", "custom", map[string]any{"password": "mqtt-secret", "port": 1883}, map[string]any{}, 0.5, &enabled})
	*b.Key = "replacement"
	b.Station = &station{"IMPORT", "restored"}
	req["file"] = b
	json.Unmarshal(post("import/preview", req, 200), &preview)
	req["revision"] = preview.Revision
	post("import/apply", req, 200)
	if s.CurrentAPIKey() != "replacement" || config.Load().WorkstationCode != "IMPORT" {
		t.Fatal("workstation/key not restored")
	}
	files, _ := filepath.Glob("backups/*.json")
	if len(files) != 1 {
		t.Fatal(files)
	}
	var row store.Device
	if err := s.db.Preload("ProtocolTemplate").First(&row).Error; err != nil || row.Enabled || row.ProtocolTemplate.Name != "custom" {
		t.Fatalf("device not restored: %v %+v", err, row)
	}
	full["secrets"] = false
	redacted := post("export", full, 200)
	for _, secret := range []string{"mqtt-secret", "replacement", "agent-secret"} {
		if bytes.Contains(redacted, []byte(secret)) {
			t.Fatal("credential leaked")
		}
	}
	req["file"] = json.RawMessage(redacted)
	json.Unmarshal(post("import/preview", req, 200), &preview)
	for _, c := range preview.Changes {
		if c.Action != "相同" {
			t.Fatal(c)
		}
	}
	req["mode"] = "replace"
	req["file"] = json.RawMessage(file)
	json.Unmarshal(post("import/preview", req, 200), &preview)
	req["revision"] = preview.Revision
	post("import/apply", req, 200)
	out, _ := s.snapshot()
	if len(*out.Devices) != 0 || len(*out.Protocols) != len(*b.Protocols)-1 {
		t.Fatal("replace failed")
	}
}
func TestBackupMergeAndValidation(t *testing.T) {
	s := isolatedBackupServer(t)
	old, _ := s.snapshot()
	old.Station.Code = "LOCAL"
	m := map[string]string{"A": "changed", "B": "new"}
	in := backup{Format: backupFormat, Version: 1, Mappings: &m, Station: &station{"NEW", ""}}
	for mode, want := range map[string]string{"add": "A.btw", "merge": "changed", "replace": "changed"} {
		next, _, err := plan(old, in, mode)
		if err != nil || (*next.Mappings)["A"] != want || (*next.Mappings)["B"] != "new" || next.Protocols != old.Protocols || mode == "add" && next.Station.Code != "LOCAL" {
			t.Fatal(mode, err)
		}
	}
	enabled := false
	in.Devices = &[]portableDevice{{"D", "D", "weight", "missing", map[string]any{}, map[string]any{}, 1, &enabled}}
	if _, _, err := plan(old, in, "merge"); err == nil {
		t.Fatal("missing dependency accepted")
	}
	in.Version = 2
	if _, _, err := plan(old, in, "merge"); err == nil {
		t.Fatal("unknown version accepted")
	}
}
func TestBackupRollback(t *testing.T) {
	s := isolatedBackupServer(t)
	if err := config.SaveAPIKey("before"); err != nil {
		t.Fatal(err)
	}
	key := "after"
	failure := errors.New("commit failed")
	err := config.WithLocalUpdate(&key, nil, nil, nil, func(write func() error) error {
		if err := write(); err != nil {
			t.Fatal(err)
		}
		return failure
	})
	if err != failure || config.Load().APIKey != "before" {
		t.Fatal("local rollback failed")
	}
	old, _ := s.snapshot()
	next, _ := s.snapshot()
	next.Station.Code = "NEW"
	*next.Protocols = append(*next.Protocols, ProtocolTemplateCreate{Name: "new", ProtocolType: "tcp", Template: map[string]any{}})
	if err := s.db.Exec(`CREATE TRIGGER fail_import BEFORE INSERT ON protocol_templates BEGIN SELECT RAISE(ABORT,'forced'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = s.applyBackup(old, next); err == nil || config.Load().WorkstationCode == "NEW" {
		t.Fatal("database failure not handled")
	}
}
