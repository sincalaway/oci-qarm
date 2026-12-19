package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 汇总所有可调参数。优先级：默认值 < config.env < 环境变量 < 命令行参数。
// 变量名与原版 a1-hunter.sh 完全兼容，旧的 config.env 可直接复用。
type Config struct {
	OCIProfile    string
	OCIConfigFile string
	OCIDomain     string
	EndpointURL   string // 仅测试/特殊 realm

	Shape           string
	OCPUs           float64
	MemoryGB        float64
	BootVolumeGB    int
	DisplayName     string
	OperatingSystem string
	OSVersion       string
	AssignPublicIP  bool
	SSHKeyFile      string

	Interval           time.Duration
	MaxBackoff         time.Duration
	Jitter             time.Duration
	DeadlineDays       float64
	DryRun             bool
	CreateNetwork      bool
	ExistingPolicy     string // shape | name | any | none
	ExistingCheckEvery int    // 每 N 次尝试复查一次已有实例
	HeartbeatHours     float64

	LogFile    string
	ResultFile string
	StateFile  string
	LockFile   string

	TelegramToken   string
	TelegramChatID  string
	TelegramAPIBase string
	WebhookURL      string
	BarkURL         string
	ServerChanKey   string
	NtfyURL         string

	CompartmentID       string
	AvailabilityDomains []string
	SubnetID            string
	ImageID             string
}

var knownKeys = map[string]bool{}

func init() {
	for _, k := range []string{"OCI_PROFILE", "OCI_CONFIG_FILE", "OCI_DOMAIN", "OCI_ENDPOINT", "OCI_BIN",
		"SHAPE", "OCPUS", "MEMORY_GB", "BOOT_VOLUME_GB", "DISPLAY_NAME", "OPERATING_SYSTEM", "OS_VERSION",
		"ASSIGN_PUBLIC_IP", "SSH_KEY_FILE", "INTERVAL", "MAX_BACKOFF", "JITTER", "DEADLINE_DAYS", "DRY_RUN",
		"CREATE_NETWORK", "EXISTING_POLICY", "EXISTING_CHECK_EVERY", "HEARTBEAT_HOURS", "LOG_FILE",
		"RESULT_FILE", "STATE_FILE", "LOCK_FILE", "TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_API_BASE",
		"WEBHOOK_URL", "BARK_URL", "SERVERCHAN_KEY", "NTFY_URL", "COMPARTMENT_ID", "AVAILABILITY_DOMAINS",
		"SUBNET_ID", "IMAGE_ID"} {
		knownKeys[k] = true
	}
}

// parseEnvFile 读取 shell 风格的 KEY=VALUE 文件（支持注释、export、引号、$VAR 展开）。
func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	lookup := func(k string) string {
		if v, ok := out[k]; ok {
			return v
		}
		if k == "HOME" {
			if h, err := os.UserHomeDir(); err == nil {
				return h
			}
		}
		return os.Getenv(k)
	}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: 无法解析: %q", path, n, line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch {
		case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
			v = v[1 : len(v)-1] // 单引号：不展开
		case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
			v = os.Expand(v[1:len(v)-1], lookup)
		default:
			if i := strings.Index(v, " #"); i >= 0 { // 行尾注释
				v = strings.TrimSpace(v[:i])
			}
			v = os.Expand(v, lookup)
		}
		if !knownKeys[k] {
			fmt.Fprintf(os.Stderr, "警告: %s:%d 未知配置项 %s（拼写错误？）\n", path, n, k)
		}
		out[k] = v
	}
	return out, sc.Err()
}

func LoadConfig(path string, explicit bool) (*Config, error) {
	vals := map[string]string{}
	if path != "" {
		m, err := parseEnvFile(path)
		if err != nil {
			if explicit || !os.IsNotExist(err) {
				return nil, fmt.Errorf("读取配置文件失败: %w", err)
			}
		}
		for k, v := range m {
			vals[k] = v
		}
	}
	for k := range knownKeys {
		if v, ok := os.LookupEnv(k); ok {
			vals[k] = v
		}
	}
	baseDir, _ := os.Getwd()
	if path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			baseDir = filepath.Dir(abs)
		}
	}

	var errs []string
	str := func(k, def string) string {
		if v, ok := vals[k]; ok {
			return v
		}
		return def
	}
	num := func(k string, def float64) float64 {
		v, ok := vals[k]
		if !ok || v == "" {
			return def
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q 不是数字", k, v))
		}
		return f
	}
	boolean := func(k string, def bool) bool {
		v, ok := vals[k]
		if !ok || v == "" {
			return def
		}
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
		errs = append(errs, fmt.Sprintf("%s=%q 不是布尔值", k, v))
		return def
	}
	secs := func(k string, def float64) time.Duration { return time.Duration(num(k, def) * float64(time.Second)) }
	file := func(k, def string) string {
		v := expandHome(str(k, def))
		if v != "" && !filepath.IsAbs(v) {
			v = filepath.Join(baseDir, v)
		}
		return v
	}

	c := &Config{
		OCIProfile:    str("OCI_PROFILE", "DEFAULT"),
		OCIConfigFile: expandHome(str("OCI_CONFIG_FILE", "~/.oci/config")),
		OCIDomain:     str("OCI_DOMAIN", "oraclecloud.com"),
		EndpointURL:   str("OCI_ENDPOINT", ""),

		Shape:           str("SHAPE", "VM.Standard.A1.Flex"),
		OCPUs:           num("OCPUS", 2),
		MemoryGB:        num("MEMORY_GB", 12),
		BootVolumeGB:    int(num("BOOT_VOLUME_GB", 50)),
		DisplayName:     str("DISPLAY_NAME", "free-instance"),
		OperatingSystem: str("OPERATING_SYSTEM", "Canonical Ubuntu"),
		OSVersion:       str("OS_VERSION", "24.04"),
		AssignPublicIP:  boolean("ASSIGN_PUBLIC_IP", true),
		SSHKeyFile:      expandHome(str("SSH_KEY_FILE", "")),

		Interval:           secs("INTERVAL", 120),
		MaxBackoff:         secs("MAX_BACKOFF", 900),
		Jitter:             secs("JITTER", 15),
		DeadlineDays:       num("DEADLINE_DAYS", 0),
		DryRun:             boolean("DRY_RUN", false),
		CreateNetwork:      boolean("CREATE_NETWORK", false),
		ExistingPolicy:     strings.ToLower(str("EXISTING_POLICY", "shape")),
		ExistingCheckEvery: int(num("EXISTING_CHECK_EVERY", 30)),
		HeartbeatHours:     num("HEARTBEAT_HOURS", 0),

		LogFile:    file("LOG_FILE", "oci-hunter.log"),
		ResultFile: file("RESULT_FILE", "result.json"),
		StateFile:  file("STATE_FILE", "oci-hunter.state.json"),
		LockFile:   file("LOCK_FILE", "oci-hunter.lock"),

		TelegramToken:   str("TELEGRAM_BOT_TOKEN", ""),
		TelegramChatID:  str("TELEGRAM_CHAT_ID", ""),
		TelegramAPIBase: strings.TrimRight(str("TELEGRAM_API_BASE", "https://api.telegram.org"), "/"),
		WebhookURL:      str("WEBHOOK_URL", ""),
		BarkURL:         strings.TrimRight(str("BARK_URL", ""), "/"),
		ServerChanKey:   str("SERVERCHAN_KEY", ""),
		NtfyURL:         str("NTFY_URL", ""),

		CompartmentID: str("COMPARTMENT_ID", ""),
		SubnetID:      str("SUBNET_ID", ""),
		ImageID:       str("IMAGE_ID", ""),
	}
	for _, ad := range strings.Split(str("AVAILABILITY_DOMAINS", ""), ",") {
		if ad = strings.TrimSpace(ad); ad != "" {
			c.AvailabilityDomains = append(c.AvailabilityDomains, ad)
		}
	}
	if c.SSHKeyFile == "" {
		c.SSHKeyFile = defaultSSHKey()
	}
	switch c.ExistingPolicy {
	case "shape", "name", "any", "none":
	default:
		errs = append(errs, fmt.Sprintf("EXISTING_POLICY=%q 只能是 shape/name/any/none", c.ExistingPolicy))
	}
	if c.Interval <= 0 {
		errs = append(errs, "INTERVAL 必须大于 0")
	}
	if c.MaxBackoff < c.Interval {
		c.MaxBackoff = c.Interval
	}
	if c.ExistingCheckEvery < 1 {
		c.ExistingCheckEvery = 1
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("配置错误:\n  %s", strings.Join(errs, "\n  "))
	}
	return c, nil
}

// defaultSSHKey 依次尝试常见公钥（原版只认 id_rsa.pub）。
func defaultSSHKey() string {
	for _, n := range []string{"id_ed25519.pub", "id_rsa.pub", "id_ecdsa.pub"} {
		p := expandHome("~/.ssh/" + n)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return expandHome("~/.ssh/id_ed25519.pub")
}

func (c *Config) IsFlex() bool { return strings.HasSuffix(c.Shape, ".Flex") }

// LoginUser 根据镜像猜测默认登录用户名。
func (c *Config) LoginUser() string {
	if strings.Contains(strings.ToLower(c.OperatingSystem), "ubuntu") {
		return "ubuntu"
	}
	return "opc"
}
