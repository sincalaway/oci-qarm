package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var version = "dev" // 构建时通过 -ldflags "-X main.version=..." 注入

type Logger struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *Logger) Printf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.w, "%s  %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

const usage = `oci-hunter —— 持续向 Oracle Cloud 申请 Always Free 实例，直到抢到为止。

用法:
  oci-hunter [选项] [config.env]

选项:
  -c, --config FILE     配置文件（默认 ./config.env，不存在则忽略）
  -n, --dry-run         只解析并打印配置，不创建任何东西
      --create-network  若没有子网，自动创建 VCN + 公共子网
      --test-notify     发送一条测试通知后退出
      --stats           打印累计统计后退出
  -v, --version         显示版本
  -h, --help            显示帮助

常用环境变量（也可写进 config.env，变量名与原版 a1-hunter.sh 兼容）:
  OCI_PROFILE=DEFAULT  SHAPE=VM.Standard.A1.Flex  OCPUS=2  MEMORY_GB=12
  INTERVAL=120  DEADLINE_DAYS=0  SSH_KEY_FILE=~/.ssh/id_ed25519.pub
  TELEGRAM_BOT_TOKEN / TELEGRAM_CHAT_ID / WEBHOOK_URL / BARK_URL / SERVERCHAN_KEY / NTFY_URL

退出码: 0 成功或已有实例 / 1 配置错误 / 2 认证失败 / 3 临时网络错误（可重试）/ 130 被中断
`

func main() { os.Exit(run()) }

func run() int {
	fs := flag.NewFlagSet("oci-hunter", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	var cfgPath string
	var dry, createNet, testNotify, showVer, stats bool
	fs.StringVar(&cfgPath, "c", "", "")
	fs.StringVar(&cfgPath, "config", "", "")
	fs.BoolVar(&dry, "n", false, "")
	fs.BoolVar(&dry, "dry-run", false, "")
	fs.BoolVar(&createNet, "create-network", false, "")
	fs.BoolVar(&testNotify, "test-notify", false, "")
	fs.BoolVar(&stats, "stats", false, "")
	fs.BoolVar(&showVer, "v", false, "")
	fs.BoolVar(&showVer, "version", false, "")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if showVer {
		fmt.Println("oci-hunter", version)
		return 0
	}
	explicit := cfgPath != ""
	if !explicit && fs.NArg() > 0 {
		cfgPath, explicit = fs.Arg(0), true
	}
	if cfgPath == "" {
		cfgPath = "config.env"
		if _, err := os.Stat(cfgPath); err != nil {
			if exe, err := os.Executable(); err == nil {
				alt := filepath.Join(filepath.Dir(exe), "config.env")
				if _, err := os.Stat(alt); err == nil {
					cfgPath = alt
				}
			}
		}
	}

	cfg, err := LoadConfig(cfgPath, explicit)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if dry {
		cfg.DryRun = true
	}
	if createNet {
		cfg.CreateNetwork = true
	}

	var out io.Writer = os.Stdout
	if cfg.LogFile != "" && !cfg.DryRun {
		if f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			defer f.Close()
			out = io.MultiWriter(os.Stdout, f)
		} else {
			fmt.Fprintf(os.Stderr, "警告: 无法写日志文件 %s: %v\n", cfg.LogFile, err)
		}
	}
	log := &Logger{w: out}
	notifier := NewNotifier(cfg, log.Printf)

	if stats {
		st := LoadState(cfg.StateFile)
		fmt.Printf("首次启动 %s，累计尝试 %d，容量不足 %d，限流 %d（%.1f%%），其他 %d，重启 %d 次，成功=%v\n最近错误: %s\n",
			st.FirstStart.Format("2006-01-02 15:04"), st.Attempts, st.Capacity, st.RateLimited,
			pct(st.RateLimited, st.Attempts), st.OtherErrors, st.Restarts, st.Succeeded, st.LastError)
		return 0
	}
	if testNotify {
		ch := notifier.Channels()
		if len(ch) == 0 {
			fmt.Fprintln(os.Stderr, "没有配置任何通知渠道")
			return 1
		}
		log.Printf("向 %v 发送测试通知…", ch)
		if notifier.Send("oci-hunter 测试通知", "如果你看到这条消息，说明通知配置正确。") > 0 {
			return 1
		}
		log.Printf("全部发送成功")
		return 0
	}

	prof, err := LoadOCIProfile(cfg.OCIConfigFile, cfg.OCIProfile)
	if err != nil {
		log.Printf("FATAL: %v", err)
		return 1
	}
	if cfg.Interval < 30*time.Second {
		log.Printf("警告: INTERVAL=%s 低于 30 秒 —— 会频繁触发 TooManyRequests，整体反而更慢", cfg.Interval)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	h := &Hunter{
		cfg: cfg, cli: NewClient(prof, cfg.OCIDomain, cfg.EndpointURL), tenant: prof.Tenancy, region: prof.Region,
		log: log, notify: notifier, badADs: map[string]int{},
	}

	if !cfg.DryRun {
		release, err := acquireLock(cfg.LockFile)
		if err != nil {
			log.Printf("FATAL: %v", err)
			return 1
		}
		defer release()
		h.state = LoadState(cfg.StateFile)
		if h.state.Succeeded {
			log.Printf("状态文件显示之前已成功创建实例 %s；仍会检查一次已有实例", h.state.InstanceID)
			h.state.Succeeded = false
		}
	}

	if err := h.Discover(ctx); err != nil {
		if ctx.Err() != nil {
			log.Printf("已中断")
			return 130
		}
		log.Printf("FATAL: %v", err)
		return discoverExitCode(err, log)
	}
	if cfg.DryRun {
		h.PrintDryRun(ctx)
		return 0
	}

	err = h.Run(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled):
		log.Printf("收到中断信号 —— 退出（累计尝试 %d 次）", h.state.Attempts)
		return 130
	default:
		log.Printf("FATAL: %v", err)
		if h.exitCode != 0 {
			return h.exitCode
		}
		return 1
	}
}

// discoverExitCode：配置问题 1，认证问题 2，网络/限流/服务端临时错误 3（systemd 会重启）。
func discoverExitCode(err error, log *Logger) int {
	var ce *ConfigError
	if errors.As(err, &ce) {
		return 1
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		log.Printf("看起来是临时网络错误，稍后重试即可（systemd 会自动重启）")
		return 3
	}
	switch {
	case ae.Status == 401 || ae.Status == 404:
		log.Printf("提示: 检查 ~/.oci/config 的 user/fingerprint/key_file 是否匹配，API Key 是否已在控制台上传%s", skewHint(ae))
		return 2
	case ae.Status == 429 || ae.Status >= 500:
		return 3
	}
	return 1
}
