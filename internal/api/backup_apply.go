package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/store"
)

func (s *Server) SaveAPIKey(v string) error {
	s.configGate.Lock()
	defer s.configGate.Unlock()
	if e := s.beforeChange(); e != nil {
		return e
	}
	if err := config.SaveAPIKey(v); err != nil {
		return err
	}
	s.SetAPIKey(v)
	return nil
}
func (s *Server) registerBackupRoutes(r *gin.RouterGroup) {
	g := r.Group("/api/config", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		origin := c.GetHeader("Origin")
		u, err := url.Parse(origin)
		if c.GetHeader("X-API-Key") == "" || (origin != "" && (err != nil || !strings.EqualFold(u.Host, c.Request.Host))) {
			c.AbortWithStatusJSON(403, gin.H{"detail": "请从连接器设置页面操作"})
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<20)
	})
	s.registerHistory(g)
	g.POST("/batch", s.batchExport)
	g.POST("/export", func(c *gin.Context) {
		var scope map[string]bool
		if c.ShouldBindJSON(&scope) != nil {
			c.JSON(400, gin.H{"detail": "请选择导出范围"})
			return
		}
		b, err := s.snapshot()
		if err != nil {
			c.JSON(500, gin.H{"detail": "读取配置失败"})
			return
		}
		b.selectScopes(scope)
		if scope["files"] {
			if err := b.packTemplates(); err != nil {
				c.JSON(400, gin.H{"detail": err.Error()})
				return
			}
		}
		c.IndentedJSON(200, b)
	})
	g.POST("/import/preview", s.importBackup)
	g.POST("/import/apply", s.importBackup)
}

type importRequest struct {
	Probe    bool              `json:"probe"`
	Ports    map[string]string `json:"ports"`
	Printer  string            `json:"printer"`
	File     backup            `json:"file"`
	Mode     string            `json:"mode"`
	Revision string            `json:"revision"`
}

func (s *Server) importBackup(c *gin.Context) {
	var req importRequest
	dec := json.NewDecoder(c.Request.Body)
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		c.JSON(400, gin.H{"detail": "配置文件格式错误、含未知字段或超过 32 MB"})
		return
	}
	old, err := s.snapshot()
	if err != nil {
		c.JSON(500, gin.H{"detail": "读取当前配置失败"})
		return
	}
	base := old
	base.Date = time.Time{}
	data, _ := json.Marshal([]any{base, req.File, req.Mode, req.Ports, req.Printer})
	revision := fmt.Sprintf("%x", sha256.Sum256(data))
	if e := req.File.migrate(); e != nil {
		c.JSON(400, gin.H{"detail": e.Error()})
		return
	}
	if req.File.Devices != nil {
		for _, d := range *req.File.Devices {
			if port := req.Ports[d.Code]; port != "" && d.Connection != nil {
				d.Connection["port"] = port
			}
		}
	}
	if req.File.Print != nil && req.Printer != "" {
		req.File.Print.DefaultPrinterName = req.Printer
	}
	next, changes, err := plan(old, req.File, req.Mode)
	if err != nil {
		c.JSON(400, gin.H{"detail": err.Error()})
		return
	}
	for k, changed := range map[string]bool{"API_KEY": *old.Key != *next.Key, "WORKSTATION_CODE": old.Station.Code != next.Station.Code, "WORKSTATION_NAME": old.Station.Name != next.Station.Name} {
		if _, set := os.LookupEnv(k); set && changed {
			c.JSON(409, gin.H{"detail": k + " 由环境变量控制，无法覆盖"})
			return
		}
	}
	if strings.HasSuffix(c.FullPath(), "/preview") {
		c.JSON(200, gin.H{"revision": revision, "changes": changes, "values": differences(old, next, changes), "checks": s.preflight(c.Request.Context(), next, req)})
		return
	}
	if req.Revision != revision {
		c.JSON(409, gin.H{"detail": "配置已变化，请重新预览"})
		return
	}
	path, err := autoBackup(old)
	if err != nil {
		c.JSON(500, gin.H{"detail": "自动备份失败，未执行导入"})
		return
	}
	if err := installTemplates(req.File.Files, next); err != nil {
		c.JSON(500, gin.H{"detail": "模板安装失败，未修改配置"})
		return
	}
	warning, err := s.applyBackup(old, next)
	if err != nil {
		c.JSON(500, gin.H{"detail": "导入失败：" + err.Error() + "。备份：" + path})
		return
	}
	c.JSON(200, gin.H{"backup": path, "warning": warning, "key_changed": *old.Key != *next.Key})
}
func autoBackup(b backup) (string, error) {
	if err := os.MkdirAll("backups", 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp("backups", "config_"+time.Now().Format("20060102_150405.000000000")+"_*.json")
	if err != nil {
		return "", err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err = enc.Encode(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	files := historyFiles()
	for i := 10; i < len(files); i++ {
		os.Remove(filepath.Join("backups", files[i]))
	}
	return f.Name(), nil
}
func (s *Server) applyBackup(old, next backup) (string, error) {
	var key, code, name *string
	var print *config.PrintAgentSettings
	if *old.Key != *next.Key {
		key = next.Key
	}
	if old.Station.Code != next.Station.Code {
		code = &next.Station.Code
	}
	if old.Station.Name != next.Station.Name {
		name = &next.Station.Name
	}
	if !reflect.DeepEqual(old.Print, next.Print) || !reflect.DeepEqual(old.Mappings, next.Mappings) {
		p := *next.Print
		p.TemplateMappings = *next.Mappings
		print = &p
	}
	devicesChanged := !reflect.DeepEqual(old.Devices, next.Devices) || !reflect.DeepEqual(old.Protocols, next.Protocols)
	if print != nil && s.printAgent != nil && s.printAgent.Status().ActiveJobs > 0 {
		return "", fmt.Errorf("有打印任务正在执行，请在完成后重试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if devicesChanged && s.manager != nil {
		if err := s.manager.Shutdown(ctx); err != nil {
			s.manager.Startup(context.Background())
			return "", fmt.Errorf("未能暂停设备采集")
		}
	}
	var token string
	commit := func(write func() error) error {
		return s.db.Transaction(func(tx *gorm.DB) error {
			if devicesChanged {
				if err := syncRows(tx, next); err != nil {
					return fmt.Errorf("设备或协议写入失败，请检查名称冲突")
				}
			}
			if token != "" {
				if err := tx.Create(&importCommit{Token: token}).Error; err != nil {
					return err
				}
			}
			return write()
		})
	}
	var err error
	if key != nil || code != nil || name != nil || print != nil {
		token, err = beginImport(s.db)
		if err == nil {
			err = config.WithLocalUpdate(key, code, name, print, commit)
			if recoveryErr := RecoverImport(s.db); recoveryErr != nil {
				err = fmt.Errorf("请重启连接器完成配置恢复：%w", recoveryErr)
			}
		}
	} else if devicesChanged {
		err = commit(func() error { return nil })
	}
	warning := ""
	if devicesChanged && s.manager != nil {
		if e := s.manager.Startup(context.Background()); e != nil {
			warning = "部分设备启动失败，请检查设备管理。"
		}
	}
	if err != nil {
		return "", err
	}
	s.SetWorkstation(next.Station.Code, next.Station.Name)
	s.SetAPIKey(*next.Key)
	if print != nil && s.printAgent != nil {
		if e := s.printAgent.UpdateConfig(ctx, *print); e != nil {
			warning += e.Error()
		}
	}
	return warning, nil
}

// Preserve existing IDs. Detach removed devices before deleting unreferenced templates.
func syncRows(tx *gorm.DB, b backup) error {
	var ds []store.Device
	var ps []store.ProtocolTemplate
	if err := tx.Find(&ds).Error; err != nil {
		return err
	}
	if err := tx.Find(&ps).Error; err != nil {
		return err
	}
	devices := map[string]store.Device{}
	templates := map[string]store.ProtocolTemplate{}
	ids := map[string]uint{}
	for _, d := range ds {
		devices[d.DeviceCode] = d
	}
	for _, p := range ps {
		templates[p.Name] = p
	}
	for _, p := range *b.Protocols {
		row := templates[p.Name]
		delete(templates, p.Name)
		if row.ID == 0 || row.Description != p.Description || row.ProtocolType != p.ProtocolType || row.IsSystem != p.IsSystem || !reflect.DeepEqual(store.JSONMapToMap(row.Template), p.Template) {
			row.Name = p.Name
			row.Description = p.Description
			row.ProtocolType = p.ProtocolType
			row.IsSystem = p.IsSystem
			row.Template = store.ToJSONMap(p.Template)
			if err := tx.Save(&row).Error; err != nil {
				return err
			}
		}
		ids[p.Name] = row.ID
	}
	wanted := map[string]string{}
	for _, d := range *b.Devices {
		wanted[d.Code] = d.Name
	}
	for code, row := range devices {
		if wanted[code] == "" {
			if err := tx.Delete(&row).Error; err != nil {
				return err
			}
		} else if wanted[code] != row.Name {
			if err := tx.Model(&row).Update("name", fmt.Sprintf("__import_%d_%d", row.ID, time.Now().UnixNano())).Error; err != nil {
				return err
			}
		}
	}
	for _, d := range *b.Devices {
		row := devices[d.Code]
		before := row
		row.DeviceCode = d.Code
		row.DeviceCategory = d.Category
		row.Name = d.Name
		row.ProtocolTemplateID = ids[d.Protocol]
		row.ConnectionParams = store.ToJSONMap(d.Connection)
		row.TemplateVariables = store.ToJSONMap(d.Variables)
		row.PollInterval = d.Interval
		row.Enabled = *d.Enabled
		if reflect.DeepEqual(before, row) {
			continue
		}
		if err := tx.Omit("ProtocolTemplate").Save(&row).Error; err != nil {
			return err
		}
		if !*d.Enabled && row.Enabled {
			if err := tx.Model(&row).Update("enabled", false).Error; err != nil {
				return err
			}
		}
	}
	for _, p := range templates {
		if err := tx.Delete(&p).Error; err != nil {
			return err
		}
	}
	return nil
}
