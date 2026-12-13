package api

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"io"
	"os"
	"path/filepath"
	"quantix-connector-go/internal/config"
	"strings"
)

func (b *backup) packTemplates() error {
	if b.Mappings == nil || len(*b.Mappings) == 0 {
		return errors.New("请先配置打印模板映射")
	}
	b.Version = 2
	b.Files = map[string][]byte{}
	remaining := int64(20 << 20)
	for name, path := range *b.Mappings {
		if strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") {
			return errors.New("仅支持打包本机模板文件")
		}
		if !strings.EqualFold(filepath.Ext(path), ".btw") {
			return fmt.Errorf("%s 不是 .btw 文件", name)
		}
		info, e := os.Lstat(path)
		if e != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("模板 %s 不可读", name)
		}
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		data, e := io.ReadAll(io.LimitReader(f, remaining+1))
		f.Close()
		remaining -= int64(len(data))
		if e != nil || remaining < 0 || len(data) == 0 {
			return errors.New("模板为空、读取失败或总大小超过 20 MB")
		}
		b.Files[name] = data
	}
	return nil
}
func templatePath(data []byte) string {
	dir, _ := filepath.Abs("managed-templates")
	return filepath.Join(dir, fmt.Sprintf("%x.btw", sha256.Sum256(data)))
}
func (b *backup) migrate() error {
	switch b.Version {
	case 1:
		if len(b.Files) > 0 {
			return errors.New("V1 文件不能包含模板附件")
		}
		b.Version = 2
	case 2:
	default:
		return errors.New("不支持此配置版本，请升级连接器")
	}
	for name, data := range b.Files {
		if b.Mappings == nil || (*b.Mappings)[name] == "" || len(data) == 0 {
			return errors.New("模板附件与映射不符")
		}
		(*b.Mappings)[name] = templatePath(data)
	}
	return nil
}
func installTemplates(files map[string][]byte, next backup) error {
	for name, data := range files {
		path := templatePath(data)
		if (*next.Mappings)[name] != path {
			continue
		}
		dir := filepath.Dir(path)
		if e := os.MkdirAll(dir, 0700); e != nil {
			return e
		}
		if info, e := os.Lstat(dir); e != nil || !info.IsDir() {
			return errors.New("模板目录无效")
		}
		if info, e := os.Lstat(path); e == nil {
			if !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
				return errors.New("本机模板冲突")
			}
			raw, e := os.ReadFile(path)
			if e != nil || !bytes.Equal(raw, data) {
				return errors.New("模板校验失败")
			}
			continue
		}
		if e := writeAtomic(path, data); e != nil {
			return e
		}
	}
	return nil
}
func (s *Server) batchExport(c *gin.Context) {
	var req struct {
		Stations []station       `json:"stations"`
		Scope    map[string]bool `json:"scope"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Scope == nil || len(req.Stations) < 1 || len(req.Stations) > 100 {
		c.JSON(400, gin.H{"detail": "请输入 1 到 100 个工位"})
		return
	}
	b, e := s.snapshot()
	if e != nil {
		c.JSON(500, gin.H{"detail": "读取失败"})
		return
	}
	req.Scope["secrets"] = false
	b.selectScopes(req.Scope)
	seen := map[string]bool{}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	size := 0
	for _, st := range req.Stations {
		st.Code = config.NormalizeWorkstationCode(st.Code)
		if config.ValidateWorkstationCode(st.Code) != nil || seen[st.Code] || len([]rune(st.Name)) > 64 {
			c.JSON(400, gin.H{"detail": "工位代码重复或工位信息无效"})
			return
		}
		seen[st.Code] = true
		b.Station = &st
		if b.Print != nil {
			b.Print.ClientID = st.Code
			b.Print.Enabled = false
		}
		raw, err := json.MarshalIndent(b, "", "  ")
		size += len(raw)
		if err != nil || size > 100<<20 {
			c.JSON(400, gin.H{"detail": "批量配置超过 100 MB，请分批导出"})
			return
		}
		w, err := z.Create("Quantix-" + st.Code + ".json")
		if err == nil {
			_, err = w.Write(raw)
		}
		if err != nil {
			c.Status(500)
			return
		}
	}
	if z.Close() != nil {
		c.Status(500)
		return
	}
	c.Data(200, "application/zip", buf.Bytes())
}
