package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Notifier 并发推送到所有已配置的渠道，单个渠道失败不影响其他渠道。
type Notifier struct {
	cfg  *Config
	http *http.Client
	logf func(string, ...any)
}

func NewNotifier(cfg *Config, logf func(string, ...any)) *Notifier {
	return &Notifier{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}, logf: logf}
}

func (n *Notifier) Channels() []string {
	var ch []string
	c := n.cfg
	if c.TelegramToken != "" && c.TelegramChatID != "" {
		ch = append(ch, "telegram")
	}
	if c.WebhookURL != "" {
		ch = append(ch, "webhook")
	}
	if c.BarkURL != "" {
		ch = append(ch, "bark")
	}
	if c.ServerChanKey != "" {
		ch = append(ch, "serverchan")
	}
	if c.NtfyURL != "" {
		ch = append(ch, "ntfy")
	}
	return ch
}

func (n *Notifier) Send(title, body string) (failed int) {
	c := n.cfg
	type job struct {
		name string
		fn   func(ctx context.Context) error
	}
	var jobs []job
	full := title + "\n" + body
	if c.TelegramToken != "" && c.TelegramChatID != "" {
		jobs = append(jobs, job{"telegram", func(ctx context.Context) error {
			return n.postForm(ctx, c.TelegramAPIBase+"/bot"+c.TelegramToken+"/sendMessage",
				url.Values{"chat_id": {c.TelegramChatID}, "text": {full}, "disable_web_page_preview": {"true"}})
		}})
	}
	if c.WebhookURL != "" {
		// content 给 Discord，text 给 Slack / Mattermost 等兼容网关（与原版一致）
		jobs = append(jobs, job{"webhook", func(ctx context.Context) error {
			return n.postJSON(ctx, c.WebhookURL, map[string]any{"content": full, "text": full})
		}})
	}
	if c.BarkURL != "" {
		jobs = append(jobs, job{"bark", func(ctx context.Context) error {
			return n.postJSON(ctx, c.BarkURL, map[string]any{"title": title, "body": body, "group": "oci-hunter", "level": "timeSensitive"})
		}})
	}
	if c.ServerChanKey != "" {
		jobs = append(jobs, job{"serverchan", func(ctx context.Context) error {
			return n.postForm(ctx, "https://sctapi.ftqq.com/"+c.ServerChanKey+".send", url.Values{"title": {title}, "desp": {body}})
		}})
	}
	if c.NtfyURL != "" {
		jobs = append(jobs, job{"ntfy", func(ctx context.Context) error {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.NtfyURL, strings.NewReader(body))
			req.Header.Set("Title", title)
			return n.do(req)
		}})
	}
	if len(jobs) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	errc := make(chan error, len(jobs))
	for _, j := range jobs {
		j := j
		go func() {
			var err error
			for i := 0; i < 3; i++ { // 简单重试，网络抖动时不至于漏掉成功通知
				if err = j.fn(ctx); err == nil {
					break
				}
				if sleepCtx(ctx, time.Duration(i+1)*2*time.Second) != nil {
					break
				}
			}
			if err != nil {
				err = fmt.Errorf("%s: %w", j.name, err)
			}
			errc <- err
		}()
	}
	for range jobs {
		if err := <-errc; err != nil {
			failed++
			n.logf("警告: 通知发送失败 %v", err)
		}
	}
	return failed
}

func (n *Notifier) postJSON(ctx context.Context, u string, v any) error {
	b, _ := json.Marshal(v)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return n.do(req)
}

func (n *Notifier) postForm(ctx context.Context, u string, v url.Values) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(v.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return n.do(req)
}

func (n *Notifier) do(req *http.Request) error {
	resp, err := n.http.Do(req)
	if err != nil {
		return redact(err, n.cfg)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// redact 避免把 bot token 等敏感信息写进日志。
func redact(err error, c *Config) error {
	s := err.Error()
	for _, secret := range []string{c.TelegramToken, c.ServerChanKey, c.WebhookURL, c.BarkURL} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	return fmt.Errorf("%s", s)
}
