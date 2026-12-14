package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"quantix-connector-go/internal/config"
)

const (
	BatchPrintJobType         = "bartender_batch_v1"
	printAgentBatchTimeout    = 2 * time.Minute
	printAgentReportTimeout   = 30 * time.Second
	printAgentMaxEventRecords = 120
)

type DirectPrintJob struct {
	JobCode      string         `json:"job_code"`
	JobType      string         `json:"job_type"`
	TemplateCode string         `json:"template_code"`
	PrinterName  string         `json:"printer_name"`
	Copies       int            `json:"copies"`
	Payload      map[string]any `json:"payload"`
}

type printerSubmission struct {
	slot  chan struct{}
	users int
}

type PrintAgentService struct {
	journal            *gorm.DB
	generation         uint64
	nextSweep          time.Time
	mu                 sync.Mutex
	pollMu             sync.Mutex
	printerSubmissions map[string]*printerSubmission
	cfg                config.PrintAgentSettings
	status             PrintAgentStatus
	history            []PrintAgentJobRecord
	events             []PrintAgentEvent
	started            time.Time
	cancel             context.CancelFunc
	done               chan struct{}
	client             *http.Client
	execSem            chan struct{}
}

func NewPrintAgentService(cfg config.PrintAgentSettings) *PrintAgentService {
	cfg = normalizeAgentCfg(cfg)
	started := time.Now()
	return &PrintAgentService{
		cfg: cfg,
		status: PrintAgentStatus{
			Enabled:        cfg.Enabled,
			ServerURL:      cfg.ServerURL,
			ClientID:       cfg.ClientID,
			JobType:        cfg.JobType,
			WorkerCount:    cfg.MaxConcurrentJobs,
			AgentStartedAt: started,
		},
		started: started,
		client:  &http.Client{Timeout: 30 * time.Second},
		execSem: make(chan struct{}, cfg.MaxConcurrentJobs),
	}
}

func (s *PrintAgentService) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked(ctx, s.cfg)
}

func (s *PrintAgentService) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.generation++
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.status.Running = false
	s.status.ActiveJobs = 0
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *PrintAgentService) UpdateConfig(ctx context.Context, cfg config.PrintAgentSettings) error {
	cfg = normalizeAgentCfg(cfg)
	s.mu.Lock()
	s.generation++
	version := s.generation
	s.cfg = cfg
	s.status.Enabled = cfg.Enabled
	s.status.ServerURL = cfg.ServerURL
	s.status.ClientID = cfg.ClientID
	s.status.JobType = cfg.JobType
	done := s.done
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	start := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.generation != version {
			return
		}
		s.execSem = make(chan struct{}, cfg.MaxConcurrentJobs)
		s.startLocked(context.Background(), cfg)
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			go func() { <-done; start() }()
			return errors.New("配置已保存，等待原任务结束后自动应用，请检查运行状态")
		}
	}
	start()
	return nil
}

func (s *PrintAgentService) startLocked(_ context.Context, cfg config.PrintAgentSettings) {
	if !cfg.Enabled {
		return
	}
	workerCount := 1 // 每个工位只有一个 FIFO 领取器
	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := time.Now()
	s.started = started
	s.cancel = cancel
	s.done = done
	s.status.Running = true
	s.status.WorkerCount = workerCount
	s.status.AgentStartedAt = started
	go func(localCfg config.PrintAgentSettings, workers int) {
		defer close(done)
		var wg sync.WaitGroup
		if s.journal != nil {
			wg.Add(1)
			go func() { defer wg.Done(); s.syncReceipts(loopCtx, localCfg) }()
		}
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.loop(loopCtx, localCfg)
			}()
		}
		wg.Wait()
		s.mu.Lock()
		if s.done == done {
			s.status.Running = false
			s.status.ActiveJobs = 0
		}
		s.mu.Unlock()
	}(cfg, workerCount)
}

func (s *PrintAgentService) CurrentConfig() config.PrintAgentSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clonePrintAgentConfig(s.cfg)
}

func (s *PrintAgentService) TriggerPoll() error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if !cfg.Enabled {
		return fmt.Errorf("print agent is disabled")
	}
	_, err := s.pollOnce(context.Background(), cfg)
	if isContextCanceledErr(err) {
		return nil
	}
	return err
}

func boolPtrValue(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

func intPtrValue(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

func cloneBoolPtr(v *bool, fallback bool) *bool {
	out := boolPtrValue(v, fallback)
	return &out
}

func cloneIntPtr(v *int, fallback int) *int {
	out := intPtrValue(v, fallback)
	return &out
}

func normalizeAgentCfg(cfg config.PrintAgentSettings) config.PrintAgentSettings {
	out := config.PrintAgentSettings{
		Enabled:                cfg.Enabled,
		ServerURL:              strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/"),
		AgentAPIKey:            strings.TrimSpace(cfg.AgentAPIKey),
		ClientID:               strings.TrimSpace(cfg.ClientID),
		JobType:                strings.TrimSpace(cfg.JobType),
		DefaultPrinterName:     strings.TrimSpace(cfg.DefaultPrinterName),
		BartenderExecutable:    strings.TrimSpace(cfg.BartenderExecutable),
		PollIntervalMS:         cfg.PollIntervalMS,
		LongPollMS:             cfg.LongPollMS,
		MaxConcurrentJobs:      cfg.MaxConcurrentJobs,
		SkipJobsBeforeStartup:  cloneBoolPtr(cfg.SkipJobsBeforeStartup, true),
		MaxJobAgeMinutes:       cloneIntPtr(cfg.MaxJobAgeMinutes, 30),
		MissingCreatedAtPolicy: strings.TrimSpace(cfg.MissingCreatedAtPolicy),
		TemplateMappings:       cloneStringMap(cfg.TemplateMappings),
	}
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
	maxAge := intPtrValue(out.MaxJobAgeMinutes, 30)
	if maxAge < 0 {
		maxAge = 0
	}
	if maxAge > 1440 {
		maxAge = 1440
	}
	out.MaxJobAgeMinutes = &maxAge
	out.MissingCreatedAtPolicy = strings.ToLower(strings.TrimSpace(out.MissingCreatedAtPolicy))
	if out.MissingCreatedAtPolicy != "skip" {
		out.MissingCreatedAtPolicy = "print"
	}
	return out
}

func clonePrintAgentConfig(cfg config.PrintAgentSettings) config.PrintAgentSettings {
	return normalizeAgentCfg(cfg)
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
