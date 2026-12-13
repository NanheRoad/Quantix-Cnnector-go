package api

import (
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	webembed "quantix-connector-go"
	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type Server struct {
	configGate      sync.RWMutex
	cfg             config.Settings
	db              *gorm.DB
	manager         *service.DeviceManager
	serialDebug     *service.SerialDebugService
	printAgent      *service.PrintAgentService
	webFS           fs.FS
	staticFS        http.FileSystem
	apiKey          atomic.Value
	workstationCode atomic.Value
	workstationName atomic.Value
}

func NewServer(cfg config.Settings, db *gorm.DB, manager *service.DeviceManager, serialDebug *service.SerialDebugService, printAgent *service.PrintAgentService) *Server {
	s := &Server{cfg: cfg, db: db, manager: manager, serialDebug: serialDebug, printAgent: printAgent}
	s.apiKey.Store(strings.TrimSpace(cfg.APIKey))
	s.workstationCode.Store(config.NormalizeWorkstationCode(cfg.WorkstationCode))
	s.workstationName.Store(config.NormalizeWorkstationName(cfg.WorkstationName))
	webFS, err := webembed.WebFS()
	if err == nil {
		s.webFS = webFS
		if staticFS, subErr := fs.Sub(webFS, "static"); subErr == nil {
			s.staticFS = http.FS(staticFS)
		}
	}
	return s
}

func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(corsMiddleware())
	r.GET("/health", func(c *gin.Context) {
		health := s.manager.HealthSnapshot()
		health["connector_contract_version"] = connectorContractVersion
		health["workstation_code"] = s.CurrentWorkstationCode()
		health["workstation_name"] = s.CurrentWorkstationName()
		c.JSON(http.StatusOK, health)
	})
	r.GET("/", s.serveIndex)
	if s.staticFS != nil {
		r.StaticFS("/static", s.staticFS)
	} else {
		r.Static("/static", "web/static")
	}
	r.GET("/openapi.json", s.openapi)
	r.GET("/docs", s.docsPage)
	r.GET("/ws", s.websocketStream)

	protected := r.Group("/")
	protected.Use(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/config/") || (c.Request.Method != "GET" && changeRoute.MatchString(c.FullPath())) {
			s.configGate.Lock()
			defer s.configGate.Unlock()
		} else if c.Request.Method != "GET" {
			s.configGate.RLock()
			defer s.configGate.RUnlock()
		}
		c.Next()
	}, s.requireAPIKey(), s.backupMutation)
	s.registerBackupRoutes(protected)
	s.registerDeviceRoutes(protected)
	s.registerProtocolRoutes(protected)
	s.registerCategoryRoutes(protected)
	s.registerSerialDebugRoutes(protected)
	s.registerPrintAgentRoutes(protected)
	s.registerRemotePrintRoutes(protected)
	s.registerWorkstationRoutes(protected)
	s.registerLocalFileRoutes(protected)
	return r
}

func (s *Server) verifyAPIKey(v string) bool {
	current := s.CurrentAPIKey()
	if current == "" {
		return true
	}
	return strings.TrimSpace(v) == current
}

func (s *Server) CurrentAPIKey() string {
	if raw := s.apiKey.Load(); raw != nil {
		if v, ok := raw.(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Server) SetAPIKey(v string) {
	s.apiKey.Store(strings.TrimSpace(v))
}

func (s *Server) CurrentWorkstationCode() string {
	if raw := s.workstationCode.Load(); raw != nil {
		if v, ok := raw.(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Server) CurrentWorkstationName() string {
	if raw := s.workstationName.Load(); raw != nil {
		if v, ok := raw.(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Server) SetWorkstation(code, name string) {
	s.workstationCode.Store(config.NormalizeWorkstationCode(code))
	s.workstationName.Store(config.NormalizeWorkstationName(name))
}

func (s *Server) requireAPIKey() gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("X-API-Key")
		query := c.Query("api_key")
		key := header
		if key == "" {
			key = query
		}
		if !s.verifyAPIKey(key) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"detail": "Invalid API key"})
			return
		}
		c.Next()
	}
}

func corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "*")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "*")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
