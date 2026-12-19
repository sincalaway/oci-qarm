package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"time"
)

type Hunter struct {
	cfg    *Config
	cli    *Client
	tenant string
	region string
	log    *Logger
	notify *Notifier
	state  *State
	sshKey string

	ads       []string
	badADs    map[string]int
	launchReq LaunchDetails
	exitCode  int
}

var errFatal = errors.New("fatal")

// ConfigError 表示需要用户修改配置才能解决的问题（重试无意义）。
type ConfigError struct{ msg string }

func (e *ConfigError) Error() string { return e.msg }

func cfgErr(format string, a ...any) error { return &ConfigError{fmt.Sprintf(format, a...)} }

// ---------- 发现阶段：补全用户未配置的一切 ----------

func (h *Hunter) Discover(ctx context.Context) error {
	c := h.cfg
	b, err := os.ReadFile(c.SSHKeyFile)
	if err != nil {
		return cfgErr("找不到 SSH 公钥 %s（用 ssh-keygen -t ed25519 生成一个，或设置 SSH_KEY_FILE）", c.SSHKeyFile)
	}
	h.sshKey = strings.TrimSpace(string(b))
	if !strings.HasPrefix(h.sshKey, "ssh-") && !strings.HasPrefix(h.sshKey, "ecdsa-") {
		return cfgErr("%s 看起来不是 SSH 公钥（是不是误填了私钥？）", c.SSHKeyFile)
	}

	if c.CompartmentID == "" {
		c.CompartmentID = h.tenant // 租户根 compartment，Always Free 资源通常在这里
		h.log.Printf("自动发现 compartment（租户根）: ...%s", tail(c.CompartmentID))
	}

	if len(c.AvailabilityDomains) == 0 {
		ads, err := h.cli.ListADs(ctx, c.CompartmentID)
		if err != nil {
			return fmt.Errorf("列出可用域失败: %w", err)
		}
		for _, a := range ads {
			c.AvailabilityDomains = append(c.AvailabilityDomains, a.Name)
		}
		if len(c.AvailabilityDomains) == 0 {
			return cfgErr("没有可用域")
		}
		h.log.Printf("自动发现可用域: %s", strings.Join(c.AvailabilityDomains, ", "))
	}
	h.ads = append([]string(nil), c.AvailabilityDomains...)

	if c.SubnetID == "" {
		subs, err := h.cli.ListSubnets(ctx, c.CompartmentID)
		if err != nil {
			return fmt.Errorf("列出子网失败: %w", err)
		}
		if s := pickSubnet(subs, c.AssignPublicIP); s != nil {
			c.SubnetID = s.ID
			h.log.Printf("自动发现子网: %s (...%s)", s.DisplayName, tail(s.ID))
			if c.AssignPublicIP && s.ProhibitPublicIPOnVnic {
				h.log.Printf("警告: 只找到私有子网，实例将无法分配公网 IP。考虑 CREATE_NETWORK=1 或 ASSIGN_PUBLIC_IP=false")
			}
		} else if c.CreateNetwork {
			if c.DryRun {
				h.log.Printf("（dry-run）没有子网，正式运行时会自动创建 VCN + 公共子网")
				c.SubnetID = "<将自动创建>"
			} else {
				h.log.Printf("没有子网，CREATE_NETWORK=1 —— 正在创建 VCN、网关、路由与子网")
				if c.SubnetID, err = h.cli.CreatePublicNetwork(ctx, c.CompartmentID, h.log.Printf); err != nil {
					return err
				}
			}
		} else {
			return cfgErr("没有找到子网。请在控制台创建带公共子网的 VCN，或使用 --create-network 让本工具自动创建")
		}
	}

	if c.ImageID == "" {
		img, err := h.cli.FindImage(ctx, c.CompartmentID, c.OperatingSystem, c.OSVersion, c.Shape)
		if err != nil {
			return err
		}
		if img == nil {
			return cfgErr("找不到适用于 %s 的 %s %s 镜像（检查 OPERATING_SYSTEM / OS_VERSION，或直接设置 IMAGE_ID）", c.Shape, c.OperatingSystem, c.OSVersion)
		}
		c.ImageID = img.ID
		h.log.Printf("自动发现镜像: %s (...%s)", img.DisplayName, tail(img.ID))
	}

	h.launchReq = LaunchDetails{
		CompartmentID: c.CompartmentID,
		DisplayName:   c.DisplayName,
		Shape:         c.Shape,
		SourceDetails: map[string]any{"sourceType": "image", "imageId": c.ImageID, "bootVolumeSizeInGBs": c.BootVolumeGB},
		// 不指定 faultDomain：让 Oracle 自己挑，能显著提高命中率
		CreateVnicDetails: map[string]any{"subnetId": c.SubnetID, "assignPublicIp": c.AssignPublicIP},
		Metadata:          map[string]string{"ssh_authorized_keys": h.sshKey},
	}
	// Flex 机型需要 shapeConfig；固定机型（E2.1.Micro）不能带
	if c.IsFlex() {
		h.launchReq.ShapeConfig = &ShapeConfig{Ocpus: c.OCPUs, MemoryInGBs: c.MemoryGB}
	}
	return nil
}

// pickSubnet 优先选择：可用、允许公网 IP、区域子网（不绑定 AD，才能轮换所有 AD）。
func pickSubnet(subs []Subnet, wantPublic bool) *Subnet {
	var cand []Subnet
	for _, s := range subs {
		if s.LifecycleState == "" || s.LifecycleState == "AVAILABLE" {
			cand = append(cand, s)
		}
	}
	if len(cand) == 0 {
		return nil
	}
	score := func(s Subnet) int {
		n := 0
		if wantPublic && !s.ProhibitPublicIPOnVnic {
			n += 2
		}
		if s.AvailabilityDomain == "" {
			n++
		}
		return n
	}
	sort.SliceStable(cand, func(i, j int) bool { return score(cand[i]) > score(cand[j]) })
	return &cand[0]
}

// existing 返回会让我们停止抢机的已有实例。
func (h *Hunter) existing(ctx context.Context) ([]Instance, error) {
	if h.cfg.ExistingPolicy == "none" {
		return nil, nil
	}
	list, err := h.cli.ListInstances(ctx, h.cfg.CompartmentID)
	if err != nil {
		return nil, err
	}
	var hit []Instance
	for _, in := range list {
		if in.LifecycleState == "TERMINATED" || in.LifecycleState == "TERMINATING" {
			continue
		}
		switch h.cfg.ExistingPolicy {
		case "any":
			hit = append(hit, in)
		case "name":
			if in.DisplayName == h.cfg.DisplayName {
				hit = append(hit, in)
			}
		case "shape":
			if in.Shape == h.cfg.Shape {
				hit = append(hit, in)
			}
		}
	}
	return hit, nil
}

func describe(ins []Instance) string {
	var s []string
	for _, i := range ins {
		s = append(s, fmt.Sprintf("%s(%s,%s)", i.DisplayName, i.Shape, i.LifecycleState))
	}
	return strings.Join(s, ", ")
}

func (h *Hunter) PrintDryRun(ctx context.Context) {
	c := h.cfg
	shape := c.Shape
	if c.IsFlex() {
		shape += fmt.Sprintf(" %g OCPU / %g GB", c.OCPUs, c.MemoryGB)
	}
	h.log.Printf("DRY RUN —— 已解析配置，不会创建任何东西:")
	h.log.Printf("  区域:        %s", h.region)
	h.log.Printf("  profile:     %s", c.OCIProfile)
	h.log.Printf("  机型:        %s，启动盘 %d GB", shape, c.BootVolumeGB)
	h.log.Printf("  compartment: %s", c.CompartmentID)
	h.log.Printf("  可用域:      %s", strings.Join(c.AvailabilityDomains, ", "))
	h.log.Printf("  子网:        %s", c.SubnetID)
	h.log.Printf("  镜像:        %s", c.ImageID)
	h.log.Printf("  SSH 公钥:    %s", c.SSHKeyFile)
	h.log.Printf("  节奏:        每 %s（+0~%s 抖动），退避上限 %s，期限 %g 天", c.Interval, c.Jitter, c.MaxBackoff, c.DeadlineDays)
	h.log.Printf("  已有实例策略: %s，每 %d 次尝试复查一次", c.ExistingPolicy, c.ExistingCheckEvery)
	if ch := h.notify.Channels(); len(ch) > 0 {
		h.log.Printf("  通知渠道:    %s", strings.Join(ch, ", "))
	} else {
		h.log.Printf("  通知渠道:    （未配置）")
	}
	if ex, err := h.existing(ctx); err != nil {
		h.log.Printf("  已有实例:    查询失败: %v", err)
	} else if len(ex) > 0 {
		h.log.Printf("  已有实例:    %s（正式运行会立即退出）", describe(ex))
	} else {
		h.log.Printf("  已有实例:    无 —— 正式运行将开始抢机")
	}
}

// ---------- 主循环 ----------

func (h *Hunter) Run(ctx context.Context) error {
	c := h.cfg
	st := h.state
	st.Restarts++
	st.Save()

	var deadline time.Time
	if c.DeadlineDays > 0 {
		deadline = time.Now().Add(time.Duration(c.DeadlineDays * 24 * float64(time.Hour)))
	}
	shape := c.Shape
	if c.IsFlex() {
		shape += fmt.Sprintf(" %g/%gGB", c.OCPUs, c.MemoryGB)
	}
	h.log.Printf("=== oci-hunter %s 启动 —— %s，%d 个可用域，每 %s 一次（累计已尝试 %d 次）===",
		version, shape, len(h.ads), c.Interval, st.Attempts)

	backoff := c.Interval
	checkExisting := true // 启动时先查一次
	sinceCheck := 0
	var pendingToken, pendingAD string // 上一次结果不确定时，用相同 token 重放（幂等）
	consecutiveLimit := 0
	attempt := 0

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			h.log.Printf("=== 已到 %g 天期限，未抢到实例，退出 ===", c.DeadlineDays)
			h.notify.Send("oci-hunter 已到期限", fmt.Sprintf("%g 天内未抢到 %s，累计尝试 %d 次。", c.DeadlineDays, shape, st.Attempts))
			return nil
		}
		h.heartbeat(shape)

		// 不必每次都 list 实例（原版每次都查，等于把 API 调用翻倍、更容易触发 429）。
		// 只在启动、结果不确定、以及每 N 次时复查。
		if checkExisting || sinceCheck >= c.ExistingCheckEvery {
			ex, err := h.existing(ctx)
			if err != nil {
				if fatal := h.classifyFatal(err); fatal != nil {
					return fatal
				}
				h.log.Printf("查询已有实例失败（稍后重试）: %v", err)
			} else {
				checkExisting, sinceCheck = false, 0
				if len(ex) > 0 {
					h.log.Printf("已存在符合条件的实例: %s —— 无需继续（EXISTING_POLICY=%s）", describe(ex), c.ExistingPolicy)
					return nil
				}
			}
		}

		ad := pendingAD
		token := pendingToken
		if token == "" {
			ad = h.ads[attempt%len(h.ads)]
			token = newToken()
		}
		attempt++
		sinceCheck++
		st.Attempts++
		st.LastAttempt = time.Now()
		req := h.launchReq
		req.AvailabilityDomain = ad

		actx, cancel := context.WithTimeout(ctx, 90*time.Second)
		inst, err := h.cli.Launch(actx, &req, token)
		cancel()
		pendingToken, pendingAD = "", ""

		if err == nil && inst != nil && inst.ID != "" {
			st.Succeeded, st.InstanceID = true, inst.ID
			st.Save()
			h.onSuccess(ctx, inst, ad, shape)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		n := st.Attempts
		var ae *APIError
		switch {
		case errors.As(err, &ae):
			msg := ae.Message
			switch {
			case ae.Status == 429 || ae.Code == "TooManyRequests":
				st.RateLimited++
				backoff = minDur(backoff*2, c.MaxBackoff)
				if ae.RetryAfter > backoff {
					backoff = ae.RetryAfter
				}
				h.log.Printf("#%d [%s] 被限流 —— 等待 %s", n, shortAD(ad), backoff)

			case isCapacity(ae):
				st.Capacity++
				backoff = c.Interval
				consecutiveLimit = 0
				h.log.Printf("#%d [%s] %s", n, shortAD(ad), msg)

			case ae.Code == "LimitExceeded" || ae.Code == "QuotaExceeded":
				st.OtherErrors++
				backoff = c.Interval
				consecutiveLimit++
				h.log.Printf("#%d [%s] %s: %s", n, shortAD(ad), ae.Code, msg)
				if consecutiveLimit == 20 {
					h.notify.Send("oci-hunter 警告", "连续 20 次 "+ae.Code+"："+msg+"\n可能已有实例占用了免费额度，或 OCPUS/MEMORY_GB 超出上限。")
				}

			case ae.Status == 401 || ae.Status == 404 || ae.Code == "NotAuthenticated" || ae.Code == "NotAuthorizedOrNotFound":
				return h.fatal(fmt.Sprintf("认证/授权失败（%s: %s）—— 检查 profile、API Key、compartment 与策略%s", ae.Code, msg, skewHint(ae)))

			case ae.Status == 400:
				// 参数问题通常与 AD 相关（例如该 AD 不提供此机型），把这个 AD 移出轮换
				st.OtherErrors++
				h.badADs[ad]++
				h.log.Printf("#%d [%s] 参数错误 %s: %s", n, shortAD(ad), ae.Code, msg)
				if h.badADs[ad] >= 3 {
					h.dropAD(ad)
					if len(h.ads) == 0 {
						return h.fatal("所有可用域都返回参数错误，请检查配置: " + ae.Code + ": " + msg)
					}
				}
				backoff = c.Interval

			case ae.Status >= 500:
				// 非容量类 5xx：请求可能已被受理，用同一 token 重放以保证不重复创建
				st.OtherErrors++
				pendingToken, pendingAD = token, ad
				checkExisting = true
				backoff = c.Interval
				h.log.Printf("#%d [%s] 服务端错误 %s: %s", n, shortAD(ad), ae.Code, msg)

			default:
				st.OtherErrors++
				backoff = minDur(backoff*2, c.MaxBackoff)
				h.log.Printf("#%d [%s] 意外错误 %s: %s —— 等待 %s", n, shortAD(ad), ae.Code, msg, backoff)
			}
			st.LastError = ae.Code + ": " + msg
		default:
			// 网络错误/超时：创建请求可能已经到达服务器，重放同一 token
			st.OtherErrors++
			pendingToken, pendingAD = token, ad
			checkExisting = true
			backoff = minDur(backoff*2, c.MaxBackoff)
			st.LastError = err.Error()
			h.log.Printf("#%d [%s] 网络错误: %v —— 等待 %s", n, shortAD(ad), err, backoff)
		}
		st.Save()
		if n%50 == 0 {
			h.log.Printf("统计: 累计 %d 次，容量不足 %d，限流 %d（%.0f%%），其他 %d，已运行 %s",
				st.Attempts, st.Capacity, st.RateLimited, pct(st.RateLimited, st.Attempts), st.OtherErrors, since(st.FirstStart))
		}

		if err := sleepCtx(ctx, backoff+randDur(c.Jitter)); err != nil {
			return err
		}
	}
}

func (h *Hunter) onSuccess(ctx context.Context, inst *Instance, ad, shape string) {
	c := h.cfg
	h.log.Printf("成功！第 %d 次尝试在 %s 创建了实例 %s (%s)", h.state.Attempts, ad, inst.DisplayName, inst.ID)
	h.writeResult(inst, "", "")

	// 先发一条，避免等 IP 期间出意外漏掉通知
	body := fmt.Sprintf("%s（%s）在 %s 创建成功，累计尝试 %d 次，用时 %s。\nOCID: %s",
		inst.DisplayName, shape, ad, h.state.Attempts, since(h.state.FirstStart), inst.ID)
	h.notify.Send("🎉 Oracle 免费实例已抢到", body)

	h.log.Printf("等待实例启动并获取公网 IP…")
	wctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	state, ip := h.cli.WaitPublicIP(wctx, c.CompartmentID, inst.ID, 5*time.Minute)
	if ip != "" {
		h.writeResult(inst, state, ip)
		login := fmt.Sprintf("ssh %s@%s", c.LoginUser(), ip)
		h.log.Printf("实例状态 %s，IP %s —— 登录: %s", state, ip, login)
		h.notify.Send("实例已就绪", fmt.Sprintf("%s 状态 %s\nIP: %s\n登录: %s", inst.DisplayName, state, ip, login))
	} else {
		h.log.Printf("暂未获取到 IP（状态 %s），请到控制台查看", state)
	}
}

func (h *Hunter) writeResult(inst *Instance, state, ip string) {
	out := map[string]any{"instance": inst, "region": h.region, "attempts": h.state.Attempts}
	if state != "" {
		out["lifecycleState"] = state
	}
	if ip != "" {
		out["ip"] = ip
		out["ssh"] = fmt.Sprintf("ssh %s@%s", h.cfg.LoginUser(), ip)
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	if err := os.WriteFile(h.cfg.ResultFile, b, 0o644); err != nil {
		h.log.Printf("写入 %s 失败: %v", h.cfg.ResultFile, err)
	} else {
		h.log.Printf("详情已写入 %s", h.cfg.ResultFile)
	}
}

func (h *Hunter) heartbeat(shape string) {
	if h.cfg.HeartbeatHours <= 0 {
		return
	}
	st := h.state
	if time.Since(st.LastBeatSent) < time.Duration(h.cfg.HeartbeatHours*float64(time.Hour)) {
		return
	}
	if !st.LastBeatSent.IsZero() || st.Attempts > 0 {
		h.notify.Send("oci-hunter 仍在运行", fmt.Sprintf("%s：已运行 %s，累计 %d 次，容量不足 %d，限流 %d。最近: %s",
			shape, since(st.FirstStart), st.Attempts, st.Capacity, st.RateLimited, st.LastError))
	}
	st.LastBeatSent = time.Now()
	st.Save()
}

func (h *Hunter) classifyFatal(err error) error {
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == 401 || ae.Code == "NotAuthenticated" || ae.Code == "NotAuthorizedOrNotFound") {
		return h.fatal(fmt.Sprintf("认证/授权失败（%s: %s）%s", ae.Code, ae.Message, skewHint(ae)))
	}
	return nil
}

func (h *Hunter) fatal(msg string) error {
	h.state.LastError = msg
	h.state.Save()
	h.notify.Send("oci-hunter 已停止", msg)
	h.exitCode = 2
	return fmt.Errorf("%w: %s", errFatal, msg)
}

func (h *Hunter) dropAD(ad string) {
	for i, a := range h.ads {
		if a == ad {
			h.ads = append(h.ads[:i], h.ads[i+1:]...)
			h.log.Printf("可用域 %s 连续返回参数错误，已移出轮换（剩余 %d 个）", ad, len(h.ads))
			return
		}
	}
}

// ---------- 小工具 ----------

func isCapacity(ae *APIError) bool {
	m := strings.ToLower(ae.Message)
	return strings.Contains(m, "out of host capacity") || strings.Contains(m, "out of capacity") ||
		(ae.Code == "InternalError" && ae.Status == 500 && strings.Contains(m, "capacity"))
}

func skewHint(ae *APIError) string {
	if ae.ServerDate.IsZero() {
		return ""
	}
	d := time.Since(ae.ServerDate)
	if d < 0 {
		d = -d
	}
	if d > 4*time.Minute {
		return fmt.Sprintf("。注意：本机时钟与服务器相差 %s，超过 5 分钟会导致签名失效，请同步时间（timedatectl set-ntp true）", d.Round(time.Second))
	}
	return ""
}

func shortAD(ad string) string {
	if i := strings.LastIndex(ad, ":"); i >= 0 {
		return ad[i+1:]
	}
	return ad
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randDur(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}

func since(t time.Time) string {
	d := time.Since(t).Round(time.Minute)
	if d >= 24*time.Hour {
		return fmt.Sprintf("%d天%s", int(d.Hours())/24, (d % (24 * time.Hour)).String())
	}
	return d.String()
}
