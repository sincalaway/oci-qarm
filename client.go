package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIError 是 OCI 返回的结构化错误：{"code": "...", "message": "..."}
type APIError struct {
	Status     int
	Code       string
	Message    string
	RequestID  string
	RetryAfter time.Duration
	ServerDate time.Time
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// Client 是一个极简的 OCI REST 客户端。
type Client struct {
	HTTP        *http.Client
	Signer      *Signer
	CoreURL     string // https://iaas.<region>.oraclecloud.com/20160918
	IdentityURL string // https://identity.<region>.oraclecloud.com/20160918
	UserAgent   string
}

func NewClient(p *OCIProfile, domain, endpointOverride string) *Client {
	if domain == "" {
		domain = "oraclecloud.com"
	}
	core := fmt.Sprintf("https://iaas.%s.%s/20160918", p.Region, domain)
	ident := fmt.Sprintf("https://identity.%s.%s/20160918", p.Region, domain)
	if endpointOverride != "" { // 测试或特殊 realm 使用
		core = strings.TrimRight(endpointOverride, "/") + "/20160918"
		ident = core
	}
	return &Client{
		// http.DefaultTransport 会读取 HTTPS_PROXY / HTTP_PROXY / NO_PROXY
		HTTP:        &http.Client{Timeout: 60 * time.Second},
		Signer:      &Signer{KeyID: p.KeyID(), Key: p.Key},
		CoreURL:     core,
		IdentityURL: ident,
		UserAgent:   "oci-hunter/" + version,
	}
}

// qs 按 RFC 3986 编码查询参数，保持传入顺序（签名要求顺序一致）。
func qs(kv ...string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			continue
		}
		parts = append(parts, esc(kv[i])+"="+esc(kv[i+1]))
	}
	if len(parts) == 0 {
		return ""
	}
	return "?" + strings.Join(parts, "&")
}

func esc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// Do 发送签名请求。out 非 nil 时解析 JSON 响应。返回响应头（分页用）。
func (c *Client) Do(ctx context.Context, method, fullURL string, in, out any, extra map[string]string) (http.Header, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if err := c.Signer.Sign(req, body); err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.Header, err
	}
	if resp.StatusCode >= 300 {
		ae := &APIError{Status: resp.StatusCode, RequestID: resp.Header.Get("opc-request-id")}
		var e struct{ Code, Message string }
		if json.Unmarshal(data, &e) == nil {
			ae.Code, ae.Message = e.Code, e.Message
		}
		if ae.Code == "" {
			ae.Code = http.StatusText(resp.StatusCode)
			ae.Message = strings.TrimSpace(string(data))
		}
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if s, err := strconv.Atoi(ra); err == nil {
				ae.RetryAfter = time.Duration(s) * time.Second
			}
		}
		if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
			ae.ServerDate = d
		}
		return resp.Header, ae
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.Header, fmt.Errorf("解析响应失败: %w", err)
		}
	}
	return resp.Header, nil
}

// listAll 处理 opc-next-page 分页。
func listAll[T any](ctx context.Context, c *Client, baseURL string) ([]T, error) {
	var all []T
	page := ""
	for {
		u := baseURL
		if page != "" {
			sep := "&"
			if !strings.Contains(u, "?") {
				sep = "?"
			}
			u += sep + "page=" + esc(page)
		}
		var items []T
		h, err := c.Do(ctx, http.MethodGet, u, nil, &items, nil)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		page = h.Get("opc-next-page")
		if page == "" {
			return all, nil
		}
	}
}
