package main

import (
	"bufio"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OCIProfile 是 ~/.oci/config 中一个 profile 的内容（API Key 认证所需字段）。
type OCIProfile struct {
	User        string
	Fingerprint string
	KeyFile     string
	Tenancy     string
	Region      string
	PassPhrase  string
	Key         *rsa.PrivateKey
}

// KeyID 返回签名用的 keyId：<tenancy>/<user>/<fingerprint>
func (p *OCIProfile) KeyID() string {
	return p.Tenancy + "/" + p.User + "/" + p.Fingerprint
}

// LoadOCIProfile 解析 OCI CLI 的 INI 配置文件。支持 [DEFAULT] 继承，与官方 SDK 行为一致。
func LoadOCIProfile(path, profile string) (*OCIProfile, error) {
	path = expandHome(path)
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开 OCI 配置 %s 失败: %w（先运行 `oci setup config`，或在控制台生成 API Key）", path, err)
	}
	defer f.Close()

	sections := map[string]map[string]string{}
	cur := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			cur = strings.TrimSpace(line[1 : len(line)-1])
			if sections[cur] == nil {
				sections[cur] = map[string]string{}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || cur == "" {
			continue
		}
		sections[cur][strings.TrimSpace(strings.ToLower(k))] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	sec, ok := sections[profile]
	if !ok {
		return nil, fmt.Errorf("OCI 配置 %s 中没有 profile [%s]", path, profile)
	}
	get := func(k string) string {
		if v, ok := sec[k]; ok {
			return v
		}
		return sections["DEFAULT"][k]
	}
	p := &OCIProfile{
		User:        get("user"),
		Fingerprint: get("fingerprint"),
		KeyFile:     get("key_file"),
		Tenancy:     get("tenancy"),
		Region:      get("region"),
		PassPhrase:  get("pass_phrase"),
	}
	var missing []string
	for k, v := range map[string]string{"user": p.User, "fingerprint": p.Fingerprint, "key_file": p.KeyFile, "tenancy": p.Tenancy, "region": p.Region} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("profile [%s] 缺少字段: %s（本工具只支持 API Key 认证）", profile, strings.Join(missing, ", "))
	}
	keyPath := expandHome(p.KeyFile)
	if !filepath.IsAbs(keyPath) {
		keyPath = filepath.Join(filepath.Dir(path), keyPath)
	}
	pemBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("读取私钥 %s 失败: %w", keyPath, err)
	}
	p.Key, err = ParsePrivateKey(pemBytes, p.PassPhrase)
	if err != nil {
		return nil, fmt.Errorf("解析私钥 %s 失败: %w", keyPath, err)
	}
	return p, nil
}

// ParsePrivateKey 支持 PKCS#1 / PKCS#8，以及旧式（Proc-Type: 4,ENCRYPTED）加密 PEM。
func ParsePrivateKey(pemBytes []byte, pass string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("不是 PEM 格式")
	}
	der := block.Bytes
	if block.Type == "ENCRYPTED PRIVATE KEY" {
		return nil, errors.New("暂不支持加密的 PKCS#8 私钥，请先解密：openssl rsa -in key.pem -out key_nopass.pem，并把 key_file 指向新文件")
	}
	//lint:ignore SA1019 旧式加密 PEM 仍被 OCI CLI 使用
	if x509.IsEncryptedPEMBlock(block) { //nolint:staticcheck
		if pass == "" {
			return nil, errors.New("私钥已加密但未配置 pass_phrase")
		}
		var err error
		der, err = x509.DecryptPEMBlock(block, []byte(pass)) //nolint:staticcheck
		if err != nil {
			return nil, fmt.Errorf("私钥解密失败（pass_phrase 错误？）: %w", err)
		}
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	k8, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("无法解析为 RSA 私钥: %w", err)
	}
	rk, ok := k8.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("私钥不是 RSA 类型")
	}
	return rk, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
