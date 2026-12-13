package api

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/gin-gonic/gin"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

func printers(ctx context.Context) []string {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `[Console]::OutputEncoding=[Text.Encoding]::UTF8; Get-Printer | Select-Object -ExpandProperty Name`)
	} else {
		cmd = exec.CommandContext(ctx, "lpstat", "-e")
	}
	raw, e := cmd.Output()
	if e != nil {
		return nil
	}
	names := []string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			names = append(names, v)
		}
	}
	return names
}
func details(b backup) map[string]map[string]any {
	out := map[string]map[string]any{}
	put := func(id string, v any) {
		data, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(data, &m)
		out[id] = m
	}
	put("系统工位", b.Station)
	put("系统云打印", b.Print)
	delete(out["系统云打印"], "agent_api_key")
	for _, d := range *b.Devices {
		put("设备"+d.Code, d)
		m := out["设备"+d.Code]
		delete(m, "template_variables")
		params := map[string]any{}
		for _, k := range []string{"port", "host", "baudrate", "baud_rate", "parity", "stop_bits", "data_bits", "timeout", "slave_id"} {
			if v, ok := d.Connection[k]; ok && !strings.Contains(fmt.Sprint(v), "@") {
				params[k] = v
			}
		}
		m["connection_params"] = params
	}
	for _, p := range *b.Protocols {
		put("协议"+p.Name, p)
		delete(out["协议"+p.Name], "template")
	}
	for k, v := range *b.Mappings {
		out["打印映射"+k] = map[string]any{"path": v}
	}
	return out
}
func differences(old, next backup, changes []change) []map[string]string {
	before, after := details(old), details(next)
	out := make([]map[string]string, len(changes))
	for i, c := range changes {
		if c.Action != "更新" {
			continue
		}
		k := c.Kind + c.Name
		for field, v := range after[k] {
			prev := before[k][field]
			a, b := fmt.Sprint(prev), fmt.Sprint(v)
			if a == b || strings.ContainsAny(a+b, "@?") {
				continue
			}
			if out[i] == nil {
				out[i] = map[string]string{}
			}
			if a == "" {
				a = "（空）"
			}
			if b == "" {
				b = "（空）"
			}
			out[i][field] = a + " → " + b
		}
	}
	return out
}
func (s *Server) preflight(ctx context.Context, next backup, req importRequest) gin.H {
	warnings := []string{}
	ports := []string{}
	used := map[string]string{}
	serial := map[string]string{}
	types := map[string]string{}
	for _, p := range *next.Protocols {
		types[p.Name] = p.ProtocolType
	}
	if s.serialDebug != nil {
		for _, p := range s.serialDebug.ListPorts(ctx) {
			ports = append(ports, fmt.Sprint(p["device"]))
		}
		st := s.serialDebug.Status(ctx)
		if st["connected"] == true {
			if m, ok := st["settings"].(map[string]any); ok {
				used[strings.ToUpper(fmt.Sprint(m["port"]))] = "串口调试"
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if req.File.Devices != nil {
		for _, d := range *next.Devices {
			kind := types[d.Protocol]
			if kind == "serial" || kind == "modbus_rtu" {
				port, _ := d.Connection["port"].(string)
				serial[d.Code] = port
				if !slices.Contains(ports, port) {
					warnings = append(warnings, d.Code+" 未检测到串口 "+port)
				}
				if *d.Enabled {
					key := strings.ToUpper(port)
					if other := used[key]; other != "" {
						warnings = append(warnings, d.Code+" 与 "+other+" 共用 "+port)
					}
					used[key] = d.Code
				}
				continue
			}
			if !req.Probe {
				continue
			}
			host, _ := d.Connection["host"].(string)
			port, ok := parsePort(d.Connection["port"], defaultPortForProtocol(kind))
			if !ok || host == "" {
				warnings = append(warnings, d.Code+" 地址或端口无效")
				continue
			}
			if ctx.Err() != nil {
				warnings = append(warnings, "检测超时，剩余设备未检测")
				break
			}
			dial := net.Dialer{Timeout: 600 * time.Millisecond}
			conn, e := dial.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
			if e != nil {
				warnings = append(warnings, d.Code+" TCP 连接未成功")
			} else {
				conn.Close()
			}
		}
	}
	var names []string
	check := func(label, path string) {
		if path == "" {
			return
		}
		if strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") {
			warnings = append(warnings, label+" 网络路径需手动检查")
			return
		}
		if info, e := os.Stat(path); e != nil || !info.Mode().IsRegular() {
			warnings = append(warnings, label+" 文件未找到")
		}
	}
	if req.File.Print != nil {
		check("BarTender", next.Print.BartenderExecutable)
		names = printers(ctx)
		if n := next.Print.DefaultPrinterName; n != "" && !slices.Contains(names, n) {
			warnings = append(warnings, "未检测到默认打印机 "+n)
		}
	}
	if req.File.Mappings != nil {
		for k, path := range *next.Mappings {
			if req.File.Files[k] == nil {
				check("模板 "+k, path)
			}
		}
	}
	return gin.H{"warnings": warnings, "ports": ports, "serial": serial, "printers": names}
}
