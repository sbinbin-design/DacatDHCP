package server

import (
	"DacatDHCP/internal/dhcp"
	"DacatDHCP/internal/i18n"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const defaultInstanceID = "default"

type diskConfig struct {
	Version   int              `json:"config_version"`
	WebPort   int              `json:"web_port"`
	Language  string           `json:"language"`
	Instances []InstanceConfig `json:"instances"`
}

type InstanceConfig struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	AdapterName  string              `json:"adapter_name"`
	PoolStart    string              `json:"pool_start"`
	PoolEnd      string              `json:"pool_end"`
	LeaseMinutes int                 `json:"lease_minutes"`
	Gateway      string              `json:"gateway"`
	DNSServers   []string            `json:"dns_servers"`
	StaticLeases []StaticLeaseConfig `json:"static_leases"`
}

func defaultDiskConfig() diskConfig {
	return diskConfig{Version: 2, WebPort: 8765, Instances: []InstanceConfig{{ID: defaultInstanceID,
		Name: defaultInstanceName(i18n.GetLanguage()), LeaseMinutes: 60}}}
}

func defaultInstanceName(language string) string {
	if language == i18n.LangEnUS {
		return "Default"
	}
	return "默认实例"
}

// Config is the flat format used by the old file and the config API.
func (c Config) instance(id, name string) InstanceConfig {
	return InstanceConfig{id, name, c.AdapterName, c.PoolStart, c.PoolEnd, c.LeaseMinutes, c.Gateway, c.DNSServers, c.StaticLeases}
}

func (c InstanceConfig) apiConfig(global diskConfig) Config {
	return Config{AdapterName: c.AdapterName, PoolStart: c.PoolStart, PoolEnd: c.PoolEnd,
		LeaseMinutes: c.LeaseMinutes, Gateway: c.Gateway, DNSServers: c.DNSServers,
		StaticLeases: c.StaticLeases, WebPort: global.WebPort, Language: global.Language}
}

func (a *AppServer) newDHCPServer(id string) *dhcp.Server {
	s := dhcp.NewServer()
	s.SetLogFunc(func(format string, args ...interface{}) {
		a.logger.Log("["+id+"] "+format, args...)
	})
	s.SetOnAutoStop(func(_ string) { a.notifyStatusChange() })
	return s
}

// instance is called with a.mu held. The returned config points into the current slice.
func (a *AppServer) instance(w http.ResponseWriter, r *http.Request) (*InstanceConfig, *dhcp.Server) {
	id := defaultInstanceID
	if values, ok := r.URL.Query()["instance_id"]; ok {
		id = values[0]
	}
	for i := range a.config.Instances {
		if a.config.Instances[i].ID == id {
			return &a.config.Instances[i], a.servers[id]
		}
	}
	writeError(w, http.StatusNotFound, errCodeInstanceNotFound, "实例不存在")
	return nil, nil
}

func (a *AppServer) adapterOwnedByOther(id, name string) bool {
	if name == "" {
		return false
	}
	for _, c := range a.config.Instances {
		if c.ID != id && strings.EqualFold(c.AdapterName, name) {
			return true
		}
	}
	return false
}

func (a *AppServer) handleInstances(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.mu.RLock()
		defer a.mu.RUnlock()
		type entry struct {
			ID          string            `json:"id"`
			Name        string            `json:"name"`
			AdapterName string            `json:"adapter_name"`
			Status      dhcp.ServerStatus `json:"status"`
		}
		list := make([]entry, 0, len(a.config.Instances))
		for _, c := range a.config.Instances {
			list = append(list, entry{c.ID, c.Name, c.AdapterName, a.servers[c.ID].Status()})
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"instances": list})
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, errCodeMethodNotAllowed, "方法不允许")
		return
	}
	// Serialize deletion with start/stop and shutdown. Never hold mu across Stop.
	a.lifecycle.Lock()
	defer a.lifecycle.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		writeError(w, http.StatusServiceUnavailable, errCodeServiceClosing, "服务正在关闭")
		return
	}
	if r.Method == http.MethodDelete {
		if err := requireEmptyBody(r); err != nil {
			if err == errPayloadTooLarge {
				writeError(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, "请求体过大")
			} else {
				writeError(w, http.StatusBadRequest, errCodeInvalidRequest, "请求格式错误")
			}
			return
		}
		c, s := a.instance(w, r)
		if c == nil {
			return
		}
		if c.ID == defaultInstanceID {
			writeError(w, http.StatusBadRequest, errCodeDefaultInstance, "不能删除默认实例")
			return
		}
		if s.IsRunning() {
			writeError(w, http.StatusBadRequest, errCodeServiceRunning, "服务运行中，无法删除实例")
			return
		}
		old := a.config.Instances
		remaining := make([]InstanceConfig, 0, len(old)-1)
		for _, item := range old {
			if item.ID != c.ID {
				remaining = append(remaining, item)
			}
		}
		a.config.Instances = remaining
		if err := a.saveConfig(); err != nil {
			a.config.Instances = old
			writeError(w, http.StatusInternalServerError, errCodeConfigSaveFailed, err.Error())
			return
		}
		delete(a.servers, c.ID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		if err == errPayloadTooLarge {
			writeError(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, "请求体过大")
		} else {
			writeError(w, http.StatusBadRequest, errCodeInvalidRequest, "请求格式错误")
		}
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, errCodeInvalidRequest, "实例名称不能为空")
		return
	}
	if r.Method == http.MethodPost {
		id, err := generateCSRFToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, errCodeInternalError, err.Error())
			return
		}
		c := InstanceConfig{ID: id, Name: req.Name, LeaseMinutes: 60}
		a.config.Instances = append(a.config.Instances, c)
		if err := a.saveConfig(); err != nil {
			a.config.Instances = a.config.Instances[:len(a.config.Instances)-1]
			writeError(w, http.StatusInternalServerError, errCodeConfigSaveFailed, err.Error())
			return
		}
		a.servers[id] = a.newDHCPServer(id)
		writeJSON(w, http.StatusCreated, c)
		return
	}
	c, _ := a.instance(w, r)
	if c == nil {
		return
	}
	old := c.Name
	c.Name = req.Name
	if err := a.saveConfig(); err != nil {
		c.Name = old
		writeError(w, http.StatusInternalServerError, errCodeConfigSaveFailed, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// loadConfig migrates the old flat file only after preserving its original bytes.
func (a *AppServer) loadConfig() error {
	path := filepath.Join(a.configDir, "config.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		a.config = defaultDiskConfig()
		return nil
	}
	if err != nil {
		return err
	}
	var header *struct {
		Version   int             `json:"config_version"`
		Instances json.RawMessage `json:"instances"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	if header == nil {
		return fmt.Errorf("配置必须是 JSON 对象")
	}
	switch header.Version {
	case 0, 1:
		if header.Instances != nil {
			return fmt.Errorf("包含 instances 的配置必须使用版本 2，当前版本: %d", header.Version)
		}
		legacy := DefaultConfig()
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		backup := path + ".v1.bak"
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil && !os.IsExist(err) {
			return err
		}
		if err == nil {
			_, writeErr := f.Write(data)
			closeErr := f.Close()
			if writeErr != nil || closeErr != nil {
				os.Remove(backup)
				return fmt.Errorf("备份配置失败: %v, %v", writeErr, closeErr)
			}
		}
		language := i18n.GetLanguage()
		if parsed, ok := i18n.ParseLanguage(legacy.Language); ok {
			language = parsed
		}
		a.config = diskConfig{Version: 2, WebPort: legacy.WebPort, Language: legacy.Language,
			Instances: []InstanceConfig{legacy.instance(defaultInstanceID, defaultInstanceName(language))}}
		if err := a.saveConfig(); err != nil {
			return fmt.Errorf("迁移配置失败: %w", err)
		}
	case 2:
		if err := json.Unmarshal(data, &a.config); err != nil {
			return err
		}
		seen := make(map[string]bool)
		for i, c := range a.config.Instances {
			if c.ID == "" || seen[c.ID] {
				return fmt.Errorf("实例 ID 无效: %q", c.ID)
			}
			seen[c.ID] = true
			if c.AdapterName != "" {
				for _, previous := range a.config.Instances[:i] {
					if strings.EqualFold(previous.AdapterName, c.AdapterName) {
						return fmt.Errorf("网卡 %q 同时分配给实例 %q 和 %q", c.AdapterName, previous.ID, c.ID)
					}
				}
			}
		}
		if !seen[defaultInstanceID] {
			return fmt.Errorf("缺少默认实例")
		}
	default:
		return fmt.Errorf("不支持的配置版本: %d", header.Version)
	}
	return nil
}
