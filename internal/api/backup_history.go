package api

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const policyFile = ".connector-backup-policy.json"

type backupPolicy struct {
	Changes bool `json:"changes"`
	Hours   int  `json:"hours"`
}

func policy() backupPolicy {
	var p backupPolicy
	data, _ := os.ReadFile(policyFile)
	json.Unmarshal(data, &p)
	return p
}

var historyName = regexp.MustCompile(`^config_[0-9]{8}_[0-9]{6}\.[0-9]{9}_[0-9]+\.json$`)

func historyFiles() []string {
	names := []string{}
	entries, _ := os.ReadDir("backups")
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Type().IsRegular() && historyName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}
func (s *Server) saveSnapshot() error {
	b, e := s.snapshot()
	if e != nil {
		return e
	}
	_, e = autoBackup(b)
	return e
}
func (s *Server) registerHistory(g *gin.RouterGroup) {
	g.GET("/history", func(c *gin.Context) { c.JSON(200, gin.H{"files": historyFiles(), "policy": policy()}) })
	g.GET("/history/:name", func(c *gin.Context) {
		name := c.Param("name")
		for _, n := range historyFiles() {
			if n == name {
				c.File(filepath.Join("backups", n))
				return
			}
		}
		c.JSON(404, gin.H{"detail": "备份不存在"})
	})
	g.POST("/history", func(c *gin.Context) {
		if s.saveSnapshot() != nil {
			c.JSON(500, gin.H{"detail": "创建备份失败"})
			return
		}
		c.JSON(200, gin.H{"files": historyFiles()})
	})
	g.PUT("/policy", func(c *gin.Context) {
		var p backupPolicy
		if c.ShouldBindJSON(&p) != nil || p.Hours < 0 || p.Hours > 168 {
			c.JSON(400, gin.H{"detail": "备份间隔应为 0 至 168 小时"})
			return
		}
		data, _ := json.Marshal(p)
		if writeAtomic(policyFile, data) != nil {
			c.JSON(500, gin.H{"detail": "保存失败"})
			return
		}
		c.JSON(200, p)
	})
}
func (s *Server) RunBackups(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.scheduledBackup(now)
		}
	}
}
func (s *Server) scheduledBackup(now time.Time) {
	s.configGate.Lock()
	defer s.configGate.Unlock()
	p := policy()
	if p.Hours <= 0 {
		return
	}
	files := historyFiles()
	if len(files) > 0 {
		if info, e := os.Stat(filepath.Join("backups", files[0])); e == nil && now.Sub(info.ModTime()) < time.Duration(p.Hours)*time.Hour {
			return
		}
	}
	if err := s.saveSnapshot(); err != nil {
		log.Printf("scheduled backup failed: %v", err)
	}
}

var changeRoute = regexp.MustCompile(`^/api/(workstation|print-agent/config|devices|protocols)(/import|/(by-code/)?[:a-z_]+(/enable|/disable)?)?$`)

func (s *Server) beforeChange() error {
	if policy().Changes {
		return s.saveSnapshot()
	}
	return nil
}
func (s *Server) backupMutation(c *gin.Context) {
	if c.Request.Method != "GET" && changeRoute.MatchString(c.FullPath()) && c.FullPath() != "/api/devices/test-connection" {
		if s.beforeChange() != nil {
			c.AbortWithStatusJSON(500, gin.H{"detail": "变更前备份失败，请检查磁盘权限"})
		}
	}
}
