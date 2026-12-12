// Package portal 是门户 API 的客户端。
//
// 认证：Cloudflare Access Service Token（CF-Access-Client-Id / CF-Access-Client-Secret），
// 由 Cloudflare 边缘校验；portal 侧再校验一次 X-Agent-Token 兜底。
//
// 契约见 intranet-portal/docs/API.md。
package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"time"
)

// Client 是极简的门户客户端（只用标准库）。
type Client struct {
	Base     string // https://intranet.example.com
	ClientID string // CF-Access-Client-Id
	Secret   string // CF-Access-Client-Secret
	AgentTok string // X-Agent-Token（可选，纵深防御）
	// AgentID 随 desired 一起上报：门户靠它把"网页上点的手动更新"只发给这台机器，
	// 并根据 arch 选对 32/64 位安装包。为空时保持旧行为（门户按未知处理）。
	AgentID string

	HTTP *http.Client
}

// New 构造客户端。
func New(base, clientID, secret, agentToken string) *Client {
	return &Client{
		Base:     base,
		ClientID: clientID,
		Secret:   secret,
		AgentTok: agentToken,
		HTTP:     &http.Client{Timeout: 40 * time.Second},
	}
}

// Site 是门户下发的站点（agent 只关心这三个字段）。
type Site struct {
	Slug      string `json:"slug"`
	LocalPort int    `json:"localPort"`
	Target    string `json:"target"`
}

// Uplink 是门户下发的上行目标。
type Uplink struct {
	User     string   `json:"user"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	HostKeys []string `json:"hostKeys,omitempty"` // A 的 host key，写 known_hosts 用
}

// AgentUpdate 是更新指令。
type AgentUpdate struct {
	TargetVersion string `json:"targetVersion"` // 具体版本 / hold
	MinSupported  string `json:"minSupported"`
	DownloadPath  string `json:"downloadPath"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	// Force 表示运维在网页上手动点的更新：跳过维护窗口立即执行。
	Force bool `json:"force,omitempty"`
}

// Desired 是期望状态。
type Desired struct {
	Revision int64        `json:"revision"`
	Uplink   Uplink       `json:"uplink"`
	Sites    []Site       `json:"sites"`
	Agent    *AgentUpdate `json:"agent,omitempty"`
}

// SiteStatus 是单站点运行状态。
type SiteStatus struct {
	Slug      string `json:"slug"`
	State     string `json:"state"` // starting|running|degraded|failed|stopped
	Since     string `json:"since,omitempty"`
	LastError string `json:"lastError,omitempty"`
}

// StatusReport 是上报给门户的自身状态。
type StatusReport struct {
	AgentID      string       `json:"agentId"`
	AgentVersion string       `json:"agentVersion"`
	Arch         string       `json:"arch,omitempty"` // runtime.GOARCH，门户按它选更新包
	SSHOK        bool         `json:"sshOk"`
	Sites        []SiteStatus `json:"sites"`
}

// Desired 拉取期望状态。longPoll=true 时服务端最多挂起 wait 秒，变更立刻返回，
// 这样"网页上点保存 → 秒级生效"，而不必每 30 秒轮询。
func (c *Client) Desired(ctx context.Context, revision int64, wait time.Duration) (*Desired, error) {
	q := url.Values{}
	q.Set("revision", strconv.FormatInt(revision, 10))
	// 必须带架构：门户默认 amd64，32 位机会下错更新包。
	q.Set("arch", runtime.GOARCH)
	if c.AgentID != "" {
		q.Set("agentId", c.AgentID)
	}
	if wait > 0 {
		q.Set("wait", wait.String())
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/agent/desired?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	var out Desired
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Status 上报自身与各站点状态。
func (c *Client) Status(ctx context.Context, rep StatusReport) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/agent/status", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req)

	var ignored json.RawMessage
	return c.do(req, &ignored)
}

// RegisterRequest 是安装/首次启动时的登记请求。
type RegisterRequest struct {
	AgentID     string `json:"agentId"`
	Label       string `json:"label"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"publicKey"`
	Version     string `json:"version"`
}

// Register 把本机身份与公钥登记到门户（portal 会把它写进 A 的 authorized_keys）。
func (c *Client) Register(ctx context.Context, req RegisterRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+"/api/agent/register", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.auth(httpReq)

	var ignored json.RawMessage
	return c.do(httpReq, &ignored)
}

// Download 下载自动更新包到 w。调用方负责校验 sha256。
func (c *Client) Download(ctx context.Context, path string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return err
	}
	c.auth(req)

	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("下载失败: HTTP %d", res.StatusCode)
	}
	_, err = io.Copy(w, res.Body)
	return err
}

func (c *Client) auth(req *http.Request) {
	if c.ClientID != "" {
		req.Header.Set("CF-Access-Client-Id", c.ClientID)
		req.Header.Set("CF-Access-Client-Secret", c.Secret)
	}
	if c.AgentTok != "" {
		req.Header.Set("X-Agent-Token", c.AgentTok)
	}
	req.Header.Set("User-Agent", "intranet-agent")
}

func (c *Client) do(req *http.Request, out interface{}) error {
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNoContent {
		return nil
	}
	if res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("%s %s: HTTP %d %s", req.Method, req.URL.Path, res.StatusCode, bytes.TrimSpace(body))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}
