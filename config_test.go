package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadConfigCompatWithOriginal(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.env")
	os.WriteFile(p, []byte(`# 原版 config.example.env 风格
OCI_PROFILE=MYPROF
SHAPE=VM.Standard.A1.Flex
OCPUS=4
MEMORY_GB=24
OPERATING_SYSTEM="Canonical Ubuntu"
SSH_KEY_FILE=$HOME/.ssh/x.pub
export INTERVAL=90   # 注释
AVAILABILITY_DOMAINS=aa:AD-1, aa:AD-2
WEBHOOK_URL='https://x/$NOT_EXPANDED'
`), 0o644)
	t.Setenv("HOME", "/home/u")
	t.Setenv("OCPUS", "3") // 环境变量优先于文件
	c, err := LoadConfig(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if c.OCIProfile != "MYPROF" || c.OCPUs != 3 || c.MemoryGB != 24 || c.Interval != 90*time.Second {
		t.Fatalf("解析错误: %+v", c)
	}
	if c.OperatingSystem != "Canonical Ubuntu" || c.SSHKeyFile != "/home/u/.ssh/x.pub" {
		t.Fatalf("引号/展开错误: %q %q", c.OperatingSystem, c.SSHKeyFile)
	}
	if len(c.AvailabilityDomains) != 2 || c.AvailabilityDomains[1] != "aa:AD-2" {
		t.Fatalf("AD 解析错误: %v", c.AvailabilityDomains)
	}
	if c.WebhookURL != "https://x/$NOT_EXPANDED" {
		t.Fatalf("单引号不应展开: %s", c.WebhookURL)
	}
	if c.LogFile != filepath.Join(dir, "oci-hunter.log") {
		t.Fatalf("相对路径应基于配置文件目录: %s", c.LogFile)
	}
}

func TestLoadOCIProfileInheritsDefault(t *testing.T) {
	dir := t.TempDir()
	key, _ := os.ReadFile("testdata/test_key.pem")
	os.WriteFile(filepath.Join(dir, "key.pem"), key, 0o600)
	os.WriteFile(filepath.Join(dir, "config"), []byte(`[DEFAULT]
region=ap-tokyo-1
key_file=key.pem

[OTHER]
user=ocid1.user.oc1..u
fingerprint=aa:bb
tenancy=ocid1.tenancy.oc1..t
`), 0o600)
	p, err := LoadOCIProfile(filepath.Join(dir, "config"), "OTHER")
	if err != nil {
		t.Fatal(err)
	}
	if p.Region != "ap-tokyo-1" || p.Key == nil || p.KeyID() != "ocid1.tenancy.oc1..t/ocid1.user.oc1..u/aa:bb" {
		t.Fatalf("%+v", p)
	}
}

func TestPickSubnetPrefersPublicRegional(t *testing.T) {
	s := pickSubnet([]Subnet{
		{ID: "priv", ProhibitPublicIPOnVnic: true},
		{ID: "pub-ad", AvailabilityDomain: "AD-1"},
		{ID: "pub-regional"},
		{ID: "gone", LifecycleState: "TERMINATED"},
	}, true)
	if s.ID != "pub-regional" {
		t.Fatalf("got %s", s.ID)
	}
}
