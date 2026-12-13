package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

type Settings struct {
	DBType                string
	DBName                string
	DBUser                string
	DBPassword            string
	DBHost                string
	DBPort                int
	APIKey                string
	LogLevel              string
	BackendHost           string
	BackendPort           int
	FrontendHost          string
	FrontendPort          int
	SimulateOnConnectFail bool
	WorkstationCode       string
	WorkstationName       string
	PrintAgent            PrintAgentSettings
}

type PrintAgentSettings struct {
	Enabled                bool              `json:"enabled"`
	ServerURL              string            `json:"server_url"`
	AgentAPIKey            string            `json:"agent_api_key"`
	ClientID               string            `json:"client_id"`
	JobType                string            `json:"job_type"`
	DefaultPrinterName     string            `json:"default_printer_name"`
	BartenderExecutable    string            `json:"bartender_executable"`
	PollIntervalMS         int               `json:"poll_interval_ms"`
	LongPollMS             int               `json:"long_poll_ms"`
	MaxConcurrentJobs      int               `json:"max_concurrent_jobs"`
	SkipJobsBeforeStartup  *bool             `json:"skip_jobs_before_startup,omitempty"`
	MaxJobAgeMinutes       *int              `json:"max_job_age_minutes,omitempty"`
	MissingCreatedAtPolicy string            `json:"missing_created_at_policy"`
	TemplateMappings       map[string]string `json:"template_mappings"`
}

func Load() Settings {
	local := loadLocalConfig()
	defaultAPIKey := "quantix-dev-key"
	if strings.TrimSpace(local.APIKey) != "" {
		defaultAPIKey = strings.TrimSpace(local.APIKey)
	}
	return Settings{
		DBType:                strings.ToLower(getenv("DB_TYPE", "sqlite")),
		DBName:                getenv("DB_NAME", "quantix.db"),
		DBUser:                getenv("DB_USER", ""),
		DBPassword:            getenv("DB_PASSWORD", ""),
		DBHost:                getenv("DB_HOST", "127.0.0.1"),
		DBPort:                atoi(getenv("DB_PORT", "3306"), 3306),
		APIKey:                getenv("API_KEY", defaultAPIKey),
		LogLevel:              getenv("LOG_LEVEL", "INFO"),
		BackendHost:           getenv("BACKEND_HOST", "0.0.0.0"),
		BackendPort:           atoi(getenv("BACKEND_PORT", "8000"), 8000),
		FrontendHost:          getenv("FRONTEND_HOST", "127.0.0.1"),
		FrontendPort:          atoi(getenv("FRONTEND_PORT", "8001"), 8001),
		SimulateOnConnectFail: parseBool(getenv("SIMULATE_ON_CONNECT_FAIL", "false")),
		WorkstationCode:       normalizeWorkstationCode(envOrLocal("WORKSTATION_CODE", local.WorkstationCode)),
		WorkstationName:       normalizeWorkstationName(envOrLocal("WORKSTATION_NAME", local.WorkstationName)),
		PrintAgent:            normalizePrintAgentSettings(local.PrintAgent),
	}
}

type localConfig struct {
	APIKey          string             `json:"api_key"`
	WorkstationCode string             `json:"workstation_code"`
	WorkstationName string             `json:"workstation_name"`
	PrintAgent      PrintAgentSettings `json:"print_agent"`
}

var (
	workstationCodeRegex = regexp.MustCompile(`^[A-Z0-9_-]{1,64}$`)
	localConfigMu        sync.Mutex
)

func localConfigPath() string {
	return filepath.Join(".", "quantix.local.json")
}

func loadLocalConfig() localConfig {
	path := localConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return localConfig{}
	}
	var cfg localConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return localConfig{}
	}
	return cfg
}

func SaveAPIKey(apiKey string) error {
	localConfigMu.Lock()
	defer localConfigMu.Unlock()
	cfg := loadLocalConfig()
	cfg.APIKey = strings.TrimSpace(apiKey)
	return saveLocalConfig(cfg)
}

func SavePrintAgentSettings(settings PrintAgentSettings) error {
	localConfigMu.Lock()
	defer localConfigMu.Unlock()
	cfg := loadLocalConfig()
	cfg.PrintAgent = normalizePrintAgentSettings(settings)
	return saveLocalConfig(cfg)
}

func SaveWorkstationSettings(code, name string) error {
	code = normalizeWorkstationCode(code)
	name = normalizeWorkstationName(name)
	if err := ValidateWorkstationCode(code); err != nil {
		return err
	}
	if utf8.RuneCountInString(name) > 64 {
		return fmt.Errorf("workstation_name must be at most 64 characters")
	}

	localConfigMu.Lock()
	defer localConfigMu.Unlock()
	cfg := loadLocalConfig()
	cfg.WorkstationCode = code
	cfg.WorkstationName = name
	return saveLocalConfig(cfg)
}

func ValidateWorkstationCode(code string) error {
	code = normalizeWorkstationCode(code)
	if !workstationCodeRegex.MatchString(code) {
		return fmt.Errorf("workstation_code must match ^[A-Z0-9_-]{1,64}$")
	}
	return nil
}

func NormalizeWorkstationCode(code string) string {
	return normalizeWorkstationCode(code)
}

func NormalizeWorkstationName(name string) string {
	return normalizeWorkstationName(name)
}

func normalizeWorkstationCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

func normalizeWorkstationName(name string) string {
	return strings.TrimSpace(name)
}

func envOrLocal(key, local string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return local
}

func saveLocalConfig(cfg localConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicLocalWrite(data)
}

func normalizePrintAgentSettings(in PrintAgentSettings) PrintAgentSettings {
	out := in
	out.ServerURL = strings.TrimRight(strings.TrimSpace(out.ServerURL), "/")
	out.AgentAPIKey = strings.TrimSpace(out.AgentAPIKey)
	out.ClientID = strings.TrimSpace(out.ClientID)
	out.JobType = strings.TrimSpace(out.JobType)
	if out.JobType == "" {
		out.JobType = "bartender"
	}
	out.DefaultPrinterName = strings.TrimSpace(out.DefaultPrinterName)
	out.BartenderExecutable = strings.TrimSpace(out.BartenderExecutable)
	if out.PollIntervalMS <= 0 {
		out.PollIntervalMS = 2000
	}
	if out.LongPollMS <= 0 {
		out.LongPollMS = 15000
	}
	if out.MaxConcurrentJobs <= 0 {
		out.MaxConcurrentJobs = 1
	}
	if out.MaxConcurrentJobs > 8 {
		out.MaxConcurrentJobs = 8
	}
	out.SkipJobsBeforeStartup = normalizeBoolPtr(out.SkipJobsBeforeStartup, true)
	out.MaxJobAgeMinutes = normalizeIntPtr(out.MaxJobAgeMinutes, 30, 0, 1440)
	out.MissingCreatedAtPolicy = strings.ToLower(strings.TrimSpace(out.MissingCreatedAtPolicy))
	if out.MissingCreatedAtPolicy != "skip" {
		out.MissingCreatedAtPolicy = "print"
	}
	if out.TemplateMappings == nil {
		out.TemplateMappings = map[string]string{}
	}
	cleaned := make(map[string]string, len(out.TemplateMappings))
	for k, v := range out.TemplateMappings {
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" || val == "" {
			continue
		}
		cleaned[key] = val
	}
	out.TemplateMappings = cleaned
	return out
}

func normalizeBoolPtr(in *bool, fallback bool) *bool {
	v := fallback
	if in != nil {
		v = *in
	}
	return &v
}

func normalizeIntPtr(in *int, fallback, min, max int) *int {
	v := fallback
	if in != nil {
		v = *in
	}
	if v < min {
		v = min
	}
	if max > min && v > max {
		v = max
	}
	return &v
}

func getenv(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func atoi(v string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return n
}

func parseBool(v string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	return s == "1" || s == "true" || s == "yes" || s == "on"
}

// WithLocalUpdate restores the exact previous file if the enclosing DB commit fails.
func WithLocalUpdate(key, code, name *string, print *PrintAgentSettings, commit func(func() error) error) error {
	localConfigMu.Lock()
	defer localConfigMu.Unlock()
	path := localConfigPath()
	raw, err := os.ReadFile(path)
	missing := os.IsNotExist(err)
	if err != nil && !missing {
		return err
	}
	var cfg localConfig
	if !missing {
		if err = json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
	}
	if key != nil {
		cfg.APIKey = *key
	}
	if code != nil {
		cfg.WorkstationCode = *code
	}
	if name != nil {
		cfg.WorkstationName = *name
	}
	if print != nil {
		cfg.PrintAgent = normalizePrintAgentSettings(*print)
	}
	written := false
	err = commit(func() error {
		if e := saveLocalConfig(cfg); e != nil {
			return e
		}
		written = true
		return nil
	})
	if err != nil && written {
		var restore error
		if missing {
			restore = os.Remove(path)
		} else {
			restore = atomicLocalWrite(raw)
		}
		if restore != nil {
			return fmt.Errorf("本地配置回滚失败，请使用自动备份恢复：%w", restore)
		}
	}
	return err
}
func atomicLocalWrite(data []byte) error {
	f, err := os.CreateTemp(".", ".quantix-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), localConfigPath())
}
