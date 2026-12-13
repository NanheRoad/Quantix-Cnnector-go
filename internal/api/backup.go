package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"quantix-connector-go/internal/config"
	"quantix-connector-go/internal/store"
)

const backupFormat = "quantix-connector"

type station struct {
	Code string `json:"code"`
	Name string `json:"name"`
}
type portableDevice struct {
	Code       string         `json:"device_code"`
	Name       string         `json:"name"`
	Category   string         `json:"device_category"`
	Protocol   string         `json:"protocol_template"`
	Connection map[string]any `json:"connection_params"`
	Variables  map[string]any `json:"template_variables"`
	Interval   float64        `json:"poll_interval"`
	Enabled    *bool          `json:"enabled"`
}

// Nil means omitted. Empty collections explicitly clear that scope in replace mode.
type backup struct {
	Files     map[string][]byte          `json:"template_files,omitempty"`
	Format    string                     `json:"format"`
	Version   int                        `json:"format_version"`
	Date      time.Time                  `json:"exported_at"`
	Secrets   bool                       `json:"includes_secrets"`
	Station   *station                   `json:"workstation,omitempty"`
	Key       *string                    `json:"api_key,omitempty"`
	Print     *config.PrintAgentSettings `json:"print_agent,omitempty"`
	Mappings  *map[string]string         `json:"template_mappings,omitempty"`
	Protocols *[]ProtocolTemplateCreate  `json:"protocol_templates,omitempty"`
	Devices   *[]portableDevice          `json:"devices,omitempty"`
}

func (s *Server) snapshot() (backup, error) {
	p := s.cfg.PrintAgent
	if s.printAgent != nil {
		p = s.printAgent.CurrentConfig()
	}
	mappings := maps.Clone(p.TemplateMappings)
	if mappings == nil {
		mappings = map[string]string{}
	}
	p.TemplateMappings = nil
	key := s.CurrentAPIKey()
	protocols := []ProtocolTemplateCreate{}
	devices := []portableDevice{}
	b := backup{nil, backupFormat, 1, time.Now().UTC(), true, &station{s.CurrentWorkstationCode(), s.CurrentWorkstationName()}, &key, &p, &mappings, &protocols, &devices}
	var templates []store.ProtocolTemplate
	if err := s.db.Order("name").Find(&templates).Error; err != nil {
		return b, err
	}
	names := map[uint]string{}
	for _, t := range templates {
		names[t.ID] = t.Name
		protocols = append(protocols, ProtocolTemplateCreate{t.Name, t.Description, t.ProtocolType, store.JSONMapToMap(t.Template), t.IsSystem})
	}
	var rows []store.Device
	if err := s.db.Order("device_code").Find(&rows).Error; err != nil {
		return b, err
	}
	for _, d := range rows {
		devices = append(devices, portableDevice{d.DeviceCode, d.Name, d.DeviceCategory, names[d.ProtocolTemplateID], store.JSONMapToMap(d.ConnectionParams), store.JSONMapToMap(d.TemplateVariables), d.PollInterval, &d.Enabled})
	}
	return b, nil
}

var credentialField = regexp.MustCompile(`(?i)(password|passwd|pwd|secret|token|api[_-]?key|authorization|private[_-]?key|credential)`)

// Remove known credentials on export, or restore the matching local value on import.
func filterCredentials(value, local any) {
	switch obj := value.(type) {
	case map[string]any:
		old, _ := local.(map[string]any)
		for k, v := range obj {
			if credentialField.MatchString(k) {
				delete(obj, k)
				continue
			}
			filterCredentials(v, old[k])
			if text, ok := v.(string); ok && strings.Contains(text, "://") {
				if u, e := url.Parse(text); e == nil && u.User != nil {
					u.User = nil
					obj[k] = u.String()
				}
			}
		}
		for k, v := range old {
			if credentialField.MatchString(k) {
				obj[k] = v
			}
		}
	case []any:
		old, _ := local.([]any)
		for i, v := range obj {
			var prev any
			if i < len(old) {
				prev = old[i]
			}
			filterCredentials(v, prev)
		}
	}
}
func (b *backup) selectScopes(scope map[string]bool) {
	if !scope["workstation"] {
		b.Station = nil
	}
	if !scope["print_agent"] {
		b.Print = nil
	}
	if !scope["template_mappings"] {
		b.Mappings = nil
	}
	if !scope["devices"] {
		b.Devices = nil
	}
	if !scope["protocol_templates"] && b.Devices == nil {
		b.Protocols = nil
	}
	if !scope["secrets"] {
		b.Secrets = false
		b.Key = nil
		if b.Print != nil {
			b.Print.AgentAPIKey = ""
		}
		if b.Devices != nil {
			for _, d := range *b.Devices {
				filterCredentials(d.Connection, nil)
				filterCredentials(d.Variables, nil)
			}
		}
		if b.Protocols != nil {
			for _, p := range *b.Protocols {
				filterCredentials(p.Template, nil)
			}
		}
	}
}

type change struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Fields string `json:"fields"`
}

func changedFields(a, b any) string {
	asMap := func(v any) map[string]any {
		data, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(data, &m)
		return m
	}
	old, next := asMap(a), asMap(b)
	var keys []string
	for k, v := range next {
		if !reflect.DeepEqual(old[k], v) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, "、")
}
func combine[T any](old, incoming []T, key func(T) string, mode, kind string, keep func(T) bool, changes *[]change) ([]T, error) {
	existing := map[string]T{}
	for _, v := range old {
		existing[key(v)] = v
	}
	seen := map[string]bool{}
	out := []T{}
	for _, v := range incoming {
		k := key(v)
		if strings.TrimSpace(k) == "" || seen[k] {
			return nil, fmt.Errorf("%s名称或编码为空或重复：%s", kind, k)
		}
		seen[k] = true
		c := change{kind, k, "新增", ""}
		if prev, ok := existing[k]; ok {
			switch {
			case reflect.DeepEqual(prev, v):
				c.Action = "相同"
			case mode == "add":
				c.Action = "跳过"
				v = prev
			default:
				c.Action = "更新"
				c.Fields = changedFields(prev, v)
			}
		}
		*changes = append(*changes, c)
		out = append(out, v)
	}
	for _, v := range old {
		if seen[key(v)] {
			continue
		}
		if mode == "replace" && !keep(v) {
			*changes = append(*changes, change{kind, key(v), "删除", ""})
		} else {
			out = append(out, v)
		}
	}
	return out, nil
}
func plan(old, in backup, mode string) (backup, []change, error) {
	next := old
	changes := []change{}
	fail := func(msg string) (backup, []change, error) { return old, nil, fmt.Errorf("%s", msg) }
	if in.Format != backupFormat || (in.Version != 1 && in.Version != 2) {
		return fail("仅支持 Quantix Connector V1 / V2 配置文件")
	}
	if mode != "merge" && mode != "replace" && mode != "add" {
		return fail("无效导入模式")
	}
	if in.Station != nil {
		v := *in.Station
		v.Code = config.NormalizeWorkstationCode(v.Code)
		v.Name = config.NormalizeWorkstationName(v.Name)
		if (v.Code != "" && config.ValidateWorkstationCode(v.Code) != nil) || utf8.RuneCountInString(v.Name) > 64 {
			return fail("工位信息无效")
		}
		if mode == "add" && (old.Station.Code != "" || old.Station.Name != "") {
			v = *old.Station
		}
		next.Station = &v
		changes = append(changes, compareSettings("工位", *old.Station, v, *in.Station))
	}
	if in.Secrets && in.Key != nil {
		if strings.TrimSpace(*in.Key) == "" || strings.TrimSpace(*in.Key) != *in.Key || strings.IndexFunc(*in.Key, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
			return fail("本地 API Key 无效")
		}
		if mode != "add" {
			next.Key = in.Key
		}
		changes = append(changes, compareSettings("本地 API Key", *old.Key, *next.Key, *in.Key))
	}
	if in.Print != nil {
		p := *in.Print
		if !in.Secrets {
			if mode != "add" && p.ServerURL != old.Print.ServerURL && old.Print.AgentAPIKey != "" {
				return fail("打印服务器变化，不能将本机密钥用于其他服务器")
			}
			p.AgentAPIKey = old.Print.AgentAPIKey
		}
		if p.TemplateMappings != nil || p.MaxConcurrentJobs < 1 || p.MaxConcurrentJobs > 8 || p.PollIntervalMS <= 0 || p.LongPollMS <= 0 {
			return fail("打印配置不完整或参数无效")
		}
		if mode != "add" || (old.Print.ServerURL == "" && !old.Print.Enabled && old.Print.ClientID == "" && old.Print.AgentAPIKey == "" && old.Print.DefaultPrinterName == "" && old.Print.BartenderExecutable == "") {
			next.Print = &p
		}
		changes = append(changes, compareSettings("云打印", *old.Print, *next.Print, p))
	}
	if in.Mappings != nil {
		m := maps.Clone(*old.Mappings)
		for k, v := range *in.Mappings {
			if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
				return fail("打印模板映射不能为空")
			}
			action := "新增"
			if prev, ok := m[k]; ok {
				action = "更新"
				if prev == v {
					action = "相同"
				} else if mode == "add" {
					action = "跳过"
					v = prev
				}
			}
			m[k] = v
			changes = append(changes, change{"打印映射", k, action, ""})
		}
		if mode == "replace" {
			for k := range m {
				if _, ok := (*in.Mappings)[k]; !ok {
					delete(m, k)
					changes = append(changes, change{"打印映射", k, "删除", ""})
				}
			}
		}
		next.Mappings = &m
	}
	if in.Protocols != nil {
		local := map[string]ProtocolTemplateCreate{}
		for _, p := range *old.Protocols {
			local[p.Name] = p
		}
		for i, p := range *in.Protocols {
			if p.Template == nil {
				return fail("协议模板内容缺失")
			}
			switch p.ProtocolType {
			case "serial", "mqtt", "tcp", "modbus", "modbus_rtu", "modbus_tcp":
			default:
				return fail("不支持的协议类型：" + p.ProtocolType)
			}
			if !in.Secrets {
				filterCredentials(p.Template, local[p.Name].Template)
			}
			if local[p.Name].IsSystem {
				(*in.Protocols)[i].IsSystem = true
			}
		}
		items, err := combine(*old.Protocols, *in.Protocols, func(p ProtocolTemplateCreate) string { return p.Name }, mode, "协议", func(p ProtocolTemplateCreate) bool { return p.IsSystem }, &changes)
		if err != nil {
			return old, nil, err
		}
		next.Protocols = &items
	}
	if in.Devices != nil {
		local := map[string]portableDevice{}
		for _, d := range *old.Devices {
			local[d.Code] = d
		}
		for i := range *in.Devices {
			d := &(*in.Devices)[i]
			code, e := store.NormalizeDeviceCode(d.Code)
			cat, e2 := store.NormalizeDeviceCategory(d.Category)
			if e != nil || e2 != nil || strings.TrimSpace(d.Name) == "" || d.Interval <= 0 || d.Enabled == nil || d.Connection == nil || d.Variables == nil {
				return fail("设备参数无效：" + d.Code)
			}
			d.Code = code
			d.Category = cat
			if !in.Secrets {
				prev := local[code].Connection
				if mode != "add" && prev["password"] != nil && fmt.Sprint(prev["password"]) != "" && (fmt.Sprint(prev["host"]) != fmt.Sprint(d.Connection["host"]) || fmt.Sprint(prev["port"]) != fmt.Sprint(d.Connection["port"])) {
					return fail("设备地址变化，不能将本机密码用于其他地址：" + code)
				}
				filterCredentials(d.Connection, prev)
				filterCredentials(d.Variables, local[code].Variables)
			}
		}
		items, err := combine(*old.Devices, *in.Devices, func(d portableDevice) string { return d.Code }, mode, "设备", func(portableDevice) bool { return false }, &changes)
		if err != nil {
			return old, nil, err
		}
		next.Devices = &items
	}
	names := map[string]bool{}
	templates := map[string]bool{}
	for _, p := range *next.Protocols {
		templates[p.Name] = true
	}
	for _, d := range *next.Devices {
		if names[d.Name] {
			return fail("设备重名：" + d.Name)
		}
		names[d.Name] = true
		if !templates[d.Protocol] {
			return fail("设备 " + d.Code + " 引用的协议缺失：" + d.Protocol)
		}
	}
	if in.Station == nil && in.Print == nil && in.Mappings == nil && in.Devices == nil && in.Protocols == nil && (!in.Secrets || in.Key == nil) {
		return fail("文件中没有可导入的配置")
	}
	return next, changes, nil
}
func compareSettings(name string, old, next, requested any) change {
	c := change{"系统", name, "相同", ""}
	if !reflect.DeepEqual(old, next) {
		c.Action = "更新"
		c.Fields = changedFields(old, next)
	} else if !reflect.DeepEqual(old, requested) {
		c.Action = "跳过"
	}
	return c
}
