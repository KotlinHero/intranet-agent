// Package config 读写 agent 的本地配置（agent.json）。
//
// 只有"机器特有"的东西留在这里；站点清单、上行目标（A 的地址）、端口分配
// 都由门户下发 —— 这样新机器上线只需要 portal 地址 + token + 私钥。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FileName 是配置文件名。
const FileName = "agent.json"

// SSH 隧道的两种实现：
//   - native：进程内用 golang.org/x/crypto/ssh 做 tcpip-forward（默认，零外部依赖）
//   - external：起 Git Bash 的 ssh.exe（旧实现，保留一版做回退）
const (
	SSHModeNative   = "native"
	SSHModeExternal = "external"
)

// 站点侧 HTTP 压缩开关（agent.json 的 compress 字段）。
//
// 默认开：隧道是整条链路唯一的瓶颈，文本资源在 B 上压比在 A 上压省 3–5 倍字节。
// 个别站点被压缩代理搞坏时，把它设成 "off" 再重启服务即可退回直连。
const (
	CompressOn  CompressMode = "on"
	CompressOff CompressMode = "off"
)

// CompressMode 允许写 "on"/"off"，也兼容 true/false（写错类型不该让服务起不来）。
type CompressMode string

// UnmarshalJSON 接受字符串或布尔值。
func (m *CompressMode) UnmarshalJSON(b []byte) error {
	switch strings.TrimSpace(string(b)) {
	case "true":
		*m = CompressOn
		return nil
	case "false":
		*m = CompressOff
		return nil
	}
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("compress 只能是 \"on\"/\"off\"（或 true/false）")
	}
	*m = CompressMode(strings.ToLower(strings.TrimSpace(v)))
	return nil
}

// Config 对应 agent.json。
type Config struct {
	Portal             string       `json:"portal"`                   // https://intranet.example.com
	AccessClientID     string       `json:"accessClientId"`           // Cloudflare Access Service Token
	AccessClientSecret string       `json:"accessClientSecret"`       // 与上者配对，等同口令，注意 ACL
	AgentID            string       `json:"agentId"`                  // 缺省由 MachineGuid 派生
	AgentToken         string       `json:"agentToken,omitempty"`     // X-Agent-Token（agent 接口共享令牌）
	SSHMode            string       `json:"sshMode,omitempty"`        // native（默认）| external
	SSHPath            string       `json:"sshPath"`                  // external 模式下的 ssh.exe；native 不需要
	SSHKeyPath         string       `json:"sshKeyPath"`               // 私钥文件
	KnownHostsPath     string       `json:"knownHostsPath,omitempty"` // 由 portal 下发写入，避免 TOFU
	Compress           CompressMode `json:"compress,omitempty"`       // on（默认）| off：站点侧 gzip
	LogLevel           string       `json:"logLevel,omitempty"`       // debug|info|warn|error
	UpdateWindow       string       `json:"updateWindow,omitempty"`   // "02:00-05:00" 或 "always"
}

// DefaultDir 返回默认数据目录：%ProgramData%\intranet-agent。
// 用 ProgramData 而不是 exe 同级目录：服务以 LocalSystem 运行，exe 可能在只读位置。
func DefaultDir() string {
	if v := os.Getenv("INTRANET_AGENT_DIR"); v != "" {
		return v
	}
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "intranet-agent")
	}
	return `C:\ProgramData\intranet-agent`
}

// Path 返回默认配置路径。
func Path() string { return filepath.Join(DefaultDir(), FileName) }

// Load 从 path 读取配置；path 为空时用默认路径。
func Load(path string) (*Config, error) {
	if path == "" {
		path = Path()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	c.ApplyDefaults(path)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Save 原子写入。先写同目录临时文件再 rename，避免服务重启时读到半个文件。
func (c *Config) Save(path string) error {
	if path == "" {
		path = Path()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// 配置里有 Access Client Secret，只给当前用户/系统读。
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ApplyDefaults 补齐默认值。path 是配置文件路径，用来派生 known_hosts 位置。
// 注意：只在 Load/init 里调用，Save 前由调用方负责，避免把临时值写回去。
func (c *Config) ApplyDefaults(path string) {
	if strings.TrimSpace(c.SSHMode) == "" {
		c.SSHMode = SSHModeNative
	}
	c.SSHMode = strings.ToLower(strings.TrimSpace(c.SSHMode))
	if c.SSHMode == SSHModeNative && strings.TrimSpace(c.KnownHostsPath) == "" {
		c.KnownHostsPath = filepath.Join(filepath.Dir(path), "known_hosts")
	}
	c.Compress = CompressMode(strings.ToLower(strings.TrimSpace(string(c.Compress))))
	if c.Compress == "" {
		c.Compress = CompressOn
	}
}

// Native 表示走进程内 SSH。
func (c *Config) Native() bool { return c.SSHMode == SSHModeNative }

// CompressEnabled 表示是否在站点机侧压缩响应（默认开；只有显式 "off" 才关）。
func (c *Config) CompressEnabled() bool { return c.Compress != CompressOff }

// Validate 做最基本的完整性检查（不校验远端可达性，那是 check 的事）。
func (c *Config) Validate() error {
	if c.SSHMode == "" {
		c.SSHMode = SSHModeNative
	}
	if c.SSHMode != SSHModeNative && c.SSHMode != SSHModeExternal {
		return fmt.Errorf("sshMode 只能是 %s 或 %s，收到 %q", SSHModeNative, SSHModeExternal, c.SSHMode)
	}

	var missing []string
	if strings.TrimSpace(c.Portal) == "" {
		missing = append(missing, "portal")
	}
	if strings.TrimSpace(c.AgentID) == "" {
		missing = append(missing, "agentId")
	}
	if c.SSHMode == SSHModeExternal && strings.TrimSpace(c.SSHPath) == "" {
		missing = append(missing, "sshPath（external 模式）")
	}
	if strings.TrimSpace(c.SSHKeyPath) == "" {
		missing = append(missing, "sshKeyPath")
	}
	if c.SSHMode == SSHModeNative && strings.TrimSpace(c.KnownHostsPath) == "" {
		missing = append(missing, "knownHostsPath（native 模式）")
	}
	if len(missing) > 0 {
		return fmt.Errorf("agent.json 缺少字段: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(c.Portal, "https://") {
		// 本地联调例外：127.0.0.1 / localhost 允许 http（线上必须 https）
		local := strings.HasPrefix(c.Portal, "http://127.0.0.1") || strings.HasPrefix(c.Portal, "http://localhost")
		if !local {
			return errors.New("portal 必须是 https:// 开头（agent token 不能走明文）")
		}
	}
	if c.Compress == "" {
		c.Compress = CompressOn
	}
	if c.Compress != CompressOn && c.Compress != CompressOff {
		return fmt.Errorf("compress 只能是 %q 或 %q，收到 %q", CompressOn, CompressOff, c.Compress)
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.UpdateWindow == "" {
		c.UpdateWindow = "02:00-05:00"
	}
	return nil
}
