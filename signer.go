package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Signer 实现 OCI 请求签名（draft-cavage-http-signatures-08，rsa-sha256，version 1）。
// 自己实现签名，因此不依赖 OCI CLI / Python / 官方 SDK，单个二进制即可运行。
type Signer struct {
	KeyID string
	Key   *rsa.PrivateKey
	Now   func() time.Time // 测试时可替换
}

// Sign 为请求补齐 date / x-content-sha256 / content-type / content-length 并写入 Authorization。
// body 为 nil 表示无请求体（GET/DELETE）。
func (s *Signer) Sign(req *http.Request, body []byte) error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if req.Header.Get("Date") == "" {
		req.Header.Set("Date", now().UTC().Format(http.TimeFormat))
	}
	headers := []string{"date", "(request-target)", "host"}
	hasBody := req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch
	if hasBody {
		if body == nil {
			body = []byte{}
		}
		sum := sha256.Sum256(body)
		req.Header.Set("X-Content-Sha256", base64.StdEncoding.EncodeToString(sum[:]))
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Content-Length", strconv.Itoa(len(body)))
		req.ContentLength = int64(len(body))
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		headers = append(headers, "content-length", "content-type", "x-content-sha256")
	}

	var sb strings.Builder
	for i, h := range headers {
		if i > 0 {
			sb.WriteByte('\n')
		}
		var v string
		switch h {
		case "(request-target)":
			v = strings.ToLower(req.Method) + " " + req.URL.RequestURI()
		case "host":
			v = req.URL.Host
			if req.Host != "" {
				v = req.Host
			}
		default:
			v = req.Header.Get(h)
		}
		sb.WriteString(h + ": " + v)
	}
	digest := sha256.Sum256([]byte(sb.String()))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.Key, crypto.SHA256, digest[:])
	if err != nil {
		return fmt.Errorf("签名失败: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf(
		`Signature version="1",headers="%s",keyId="%s",algorithm="rsa-sha256",signature="%s"`,
		strings.Join(headers, " "), s.KeyID, base64.StdEncoding.EncodeToString(sig)))
	return nil
}
