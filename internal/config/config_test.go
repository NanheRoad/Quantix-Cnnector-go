package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func useTempConfigDir(t *testing.T) string {
	t.Helper()
	original, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd failed: %v", err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir failed: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(original) })
	return dir
}

func TestLoadWorkstationUsesNormalizedLocalAndEnvironmentValues(t *testing.T) {
	useTempConfigDir(t)
	t.Setenv("WORKSTATION_CODE", "")
	t.Setenv("WORKSTATION_NAME", "")
	local := `{"workstation_code":" ws-b-weigh-01 ","workstation_name":" B线称量一 "}`
	if err := os.WriteFile(filepath.Join(".", "quantix.local.json"), []byte(local), 0o644); err != nil {
		t.Fatalf("write local config failed: %v", err)
	}

	// An explicitly present empty environment variable takes precedence over local storage.
	got := Load()
	if got.WorkstationCode != "" || got.WorkstationName != "" {
		t.Fatalf("expected empty environment values to override local config, got code=%q name=%q", got.WorkstationCode, got.WorkstationName)
	}

	t.Setenv("WORKSTATION_CODE", " ws-a-weigh-02 ")
	t.Setenv("WORKSTATION_NAME", " A线称量二 ")
	got = Load()
	if got.WorkstationCode != "WS-A-WEIGH-02" || got.WorkstationName != "A线称量二" {
		t.Fatalf("unexpected environment values: code=%q name=%q", got.WorkstationCode, got.WorkstationName)
	}
}

func TestLoadWorkstationUsesLocalValuesWhenEnvironmentMissing(t *testing.T) {
	useTempConfigDir(t)
	t.Setenv("WORKSTATION_CODE", "")
	t.Setenv("WORKSTATION_NAME", "")
	// LookupEnv is intentionally used for priority, so clear the variables entirely.
	if err := os.Unsetenv("WORKSTATION_CODE"); err != nil {
		t.Fatalf("unset code env failed: %v", err)
	}
	if err := os.Unsetenv("WORKSTATION_NAME"); err != nil {
		t.Fatalf("unset name env failed: %v", err)
	}
	local := `{"workstation_code":" ws-b-weigh-01 ","workstation_name":" B线称量一 "}`
	if err := os.WriteFile("quantix.local.json", []byte(local), 0o644); err != nil {
		t.Fatalf("write local config failed: %v", err)
	}

	got := Load()
	if got.WorkstationCode != "WS-B-WEIGH-01" || got.WorkstationName != "B线称量一" {
		t.Fatalf("unexpected local values: code=%q name=%q", got.WorkstationCode, got.WorkstationName)
	}
}

func TestSaveWorkstationPreservesOtherLocalSettings(t *testing.T) {
	useTempConfigDir(t)
	local := `{
  "api_key": "keep-api-key",
  "print_agent": {"enabled": true, "server_url": "http://print.example"}
}`
	if err := os.WriteFile("quantix.local.json", []byte(local), 0o644); err != nil {
		t.Fatalf("write local config failed: %v", err)
	}

	if err := SaveWorkstationSettings(" ws-b-weigh-01 ", " B线称量一 "); err != nil {
		t.Fatalf("save workstation failed: %v", err)
	}
	data, err := os.ReadFile("quantix.local.json")
	if err != nil {
		t.Fatalf("read local config failed: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode local config failed: %v", err)
	}
	if got["api_key"] != "keep-api-key" {
		t.Fatalf("api key was not preserved: %v", got["api_key"])
	}
	printAgent, ok := got["print_agent"].(map[string]any)
	if !ok || printAgent["server_url"] != "http://print.example" {
		t.Fatalf("print agent settings were not preserved: %v", got["print_agent"])
	}
	if got["workstation_code"] != "WS-B-WEIGH-01" || got["workstation_name"] != "B线称量一" {
		t.Fatalf("unexpected workstation settings: code=%v name=%v", got["workstation_code"], got["workstation_name"])
	}
}

func TestSaveWorkstationRejectsInvalidValues(t *testing.T) {
	useTempConfigDir(t)
	cases := []string{"", "WS B", "中文", "WS@01", strings.Repeat("A", 65)}
	for _, code := range cases {
		t.Run(code, func(t *testing.T) {
			if err := SaveWorkstationSettings(code, "name"); err == nil {
				t.Fatalf("expected invalid code %q to be rejected", code)
			}
		})
	}
	if err := SaveWorkstationSettings("WS-OK", strings.Repeat("名", 65)); err == nil {
		t.Fatalf("expected overlong workstation name to be rejected")
	}
}
