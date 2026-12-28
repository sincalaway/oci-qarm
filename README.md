# oci-qarm —— 甲骨文云免费 ARM 实例抢机器（Go 重写版）

> 完整复刻自 [ethereaglehq/oracle-free-tier-instance-hunter](https://github.com/ethereaglehq/oracle-free-tier-instance-hunter)（bash 版 `a1-hunter.sh`），用 Go 重写并做了一系列优化。
> 配置变量名与原版完全兼容，旧的 `config.env` 可以直接拿来用。

**一个单文件静态二进制，持续请求 Oracle Cloud 创建实例，直到 Always Free ARM 机（`VM.Standard.A1.Flex`，2 OCPU / 12 GB）真正到手。**
不需要 OCI CLI、不需要 Python、不需要 jq / curl，自带 OCI 请求签名，下载即用，可在 systemd 下无人值守跑几天到几周。

如果你见过这个报错然后放弃了，这个工具就是给你的：

```
InternalError: Out of host capacity.
```

📖 **完整使用说明（从注册账号、生成 API 密钥到抢到后的初始化与故障排查）：[docs/使用指南.md](docs/使用指南.md)**

---

## 为什么用 Go 重写

| | 原版 a1-hunter.sh | oci-qarm (Go) |
|---|---|---|
| 依赖 | bash + OCI CLI（Python）+ curl + jq | **无**，单个 ~5 MB 静态二进制 |
| 每次 API 调用开销 | 启动一次 Python CLI（约 1–2 秒、几十 MB 内存） | 直接 HTTPS，毫秒级、内存 <15 MB |
| 每轮 API 调用数 | **2 次**（先 list 实例，再 launch） | **1 次**（list 只在启动/异常/每 30 次时做） |
| 错误解析 | grep 文本 | 结构化 JSON + HTTP 状态码 |
| 网络超时 / 502 后 | 直接重新发起，存在重复创建风险 | 用同一个 `opc-retry-token` 幂等重放，不会多建 |
| 已有实例判断 | 有任何实例就退出（免费 E2.1.Micro 会挡住抢 A1） | 默认只看同机型，可选 shape/name/any/none |
| 某个 AD 不支持该机型 | 无限重试 | 连续 3 次参数错误自动把该 AD 移出轮换 |
| 429 限流 | 指数退避 | 指数退避 + 遵守 `Retry-After` |
| 重启后统计 | 从 0 开始，靠 grep 日志 | 持久化到 `state.json`，`--stats` 一键查看 |
| 多开保护 | 无（文档提醒“只跑一个”） | 文件锁，第二个进程直接拒绝启动 |
| 成功后 | 写 result.json | 等实例 RUNNING，查公网 IP，推送 `ssh ubuntu@IP` |
| 通知 | Telegram / Webhook | Telegram（可自定义反代）/ Webhook / **Bark / Server酱 / ntfy**，并发发送带重试；可选心跳汇报；致命错误也会通知 |
| SSH 公钥 | 只认 `id_rsa.pub` | 自动找 `id_ed25519.pub` / `id_rsa.pub` / `id_ecdsa.pub`，并检查不是误填私钥 |
| 时钟偏差 | 401 时一头雾水 | 检测到本机时钟偏差 >4 分钟会直接提示 |
| 平台 | Linux / macOS | Linux（amd64/arm64/armv7）、macOS、Windows、FreeBSD、Docker |
| 代理 | 依赖 CLI 设置 | 自动读取 `HTTPS_PROXY` |

签名实现与官方 Python SDK（oci 2.195.0）逐字节对照测试一致（见 `signer_test.go`），并已对真实 OCI 端点验证请求格式与错误解析。

## 快速开始

1. **准备 API Key**：控制台右上角头像 → 我的概要信息 → API 密钥 → 添加 API 密钥 → 下载私钥，把页面给出的配置片段粘到 `~/.oci/config`，`key_file` 指向私钥。
   （已经装过 OCI CLI 并跑过 `oci setup config` 的，什么都不用做。）
2. **准备 SSH 公钥**：没有就 `ssh-keygen -t ed25519`。
3. **下载并运行**（[Releases](https://github.com/sincalaway/oci-qarm/releases) 页面下载对应平台文件）：

```bash
# 以 Linux ARM64 为例，其他平台换成对应文件
chmod +x oci-qarm-linux-arm64 && sudo mv oci-qarm-linux-arm64 /usr/local/bin/oci-qarm

oci-qarm --dry-run        # 先看看自动解析出了什么
oci-qarm                  # 然后开抢
```

compartment、可用域、子网、镜像全部自动发现，大多数人不需要任何配置。

还没有 VCN？让它帮你建：

```bash
oci-qarm --create-network
```

从源码构建（需要 Go 1.22+）：

```bash
go build -trimpath -ldflags "-s -w" -o oci-qarm .
make dist   # 交叉编译全部平台到 dist/
```

## 常用命令

```bash
oci-qarm -c /path/config.env      # 指定配置文件
oci-qarm --test-notify            # 测试通知渠道是否配置正确
oci-qarm --stats                  # 查看跨重启的累计统计（尝试次数、限流比例等）
SHAPE=VM.Standard.E2.1.Micro oci-qarm   # 改抢 x86 小鸡（几乎随时有货）
```

退出码：`0` 成功或已有实例 · `1` 配置错误 · `2` 认证失败 · `3` 临时网络错误（可重试）· `130` 被中断。

## 让它跑在一台不睡觉的机器上

笔记本一合盖就不抢了，而机会往往只有几秒，经常在你睡觉时出现。放到树莓派、便宜 VPS，或者你另一个甲骨文账号里的机器上：

```bash
sudo mkdir -p /opt/oci-qarm && sudo cp config.env /opt/oci-qarm/
sudo chown -R ubuntu /opt/oci-qarm
sudo cp oci-qarm.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now oci-qarm
journalctl -u oci-qarm -f
```

`enable` 是关键 —— 机器重启后会自动拉起。成功或已有实例时进程以 0 退出，systemd 不会再拉起；网络临时故障会自动重启；认证失败不会无意义地反复重启。

Docker：

```bash
docker build -t oci-qarm .
docker run -d --restart=on-failure --name oci-qarm \
  -v ~/.oci:/home/nonroot/.oci:ro \
  -v ~/.ssh/id_ed25519.pub:/home/nonroot/.ssh/id_ed25519.pub:ro \
  -v $PWD:/data oci-qarm
```

> Docker 中 `~/.oci/config` 的 `key_file` 请写成 `~/.oci/xxx.pem` 这种相对 home 的形式，或改成容器内路径。

## 抢机频率

默认 **每 120 秒尝试一次**，每次再额外随机等待 0~15 秒，实际约 **2 分 ~ 2 分 15 秒一次**（每天约 650 次）。

- 每次只发 1 个创建请求，多个可用域（AD）**轮流**尝试，不会一次把所有 AD 都打一遍。
- 遇到容量不足（Out of host capacity）：按正常间隔继续。
- 遇到 429 限流：等待时间**翻倍**（240 → 480 → 900 秒），最长 `MAX_BACKOFF`（默认 900 秒 = 15 分钟）；服务端给了 `Retry-After` 则以它为准。恢复正常后回到 120 秒。
- 网络错误或意外错误：同样指数退避，上限 15 分钟。
- 每 30 次尝试（`EXISTING_CHECK_EVERY`）顺带查一次是否已有实例，避免重复创建。

调整方法：改 `config.env` 里的 `INTERVAL`、`JITTER`、`MAX_BACKOFF`，或临时用环境变量覆盖，如 `INTERVAL=180 oci-qarm`。**不建议把 `INTERVAL` 调到 60 秒以下**，实测间隔减半反而因限流让有效尝试少了 20%（见 FAQ）。

## 配置

所有项都可选。复制 `config.example.env` 为 `config.env` 修改即可。优先级：默认值 < config.env < 环境变量 < 命令行参数。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `OCI_PROFILE` | `DEFAULT` | `~/.oci/config` 中的 profile |
| `OCI_CONFIG_FILE` | `~/.oci/config` | OCI 配置文件路径 |
| `SHAPE` | `VM.Standard.A1.Flex` | 或 `VM.Standard.E2.1.Micro` |
| `OCPUS` / `MEMORY_GB` | `2` / `12` | 固定机型会忽略 |
| `BOOT_VOLUME_GB` | `50` | 免费额度共 200 GB |
| `OPERATING_SYSTEM` / `OS_VERSION` | `Canonical Ubuntu` / `24.04` | 用于自动找镜像 |
| `SSH_KEY_FILE` | 自动查找 | 写入实例的公钥 |
| `INTERVAL` | `120` | 两次尝试间隔（秒），调低前请看 FAQ |
| `JITTER` | `15` | 额外随机等待 0~N 秒 |
| `MAX_BACKOFF` | `900` | 限流退避上限 |
| `DEADLINE_DAYS` | `0` | `0` = 永远运行 |
| `EXISTING_POLICY` | `shape` | 已有实例时何时停止：`shape` / `name` / `any`（原版行为）/ `none` |
| `EXISTING_CHECK_EVERY` | `30` | 每 N 次尝试复查一次已有实例 |
| `DRY_RUN` / `CREATE_NETWORK` | `0` | 同 `--dry-run` / `--create-network` |
| `TELEGRAM_BOT_TOKEN` / `TELEGRAM_CHAT_ID` | — | Telegram 通知 |
| `TELEGRAM_API_BASE` | `https://api.telegram.org` | 国内机器可换成反代地址 |
| `WEBHOOK_URL` | — | Discord / Slack 风格 webhook |
| `BARK_URL` | — | 如 `https://api.day.app/你的Key` |
| `SERVERCHAN_KEY` | — | Server酱 SendKey（微信推送） |
| `NTFY_URL` | — | 如 `https://ntfy.sh/你的主题` |
| `HEARTBEAT_HOURS` | `0` | 每隔 N 小时推送一次运行汇报 |
| `LOG_FILE` / `RESULT_FILE` / `STATE_FILE` / `LOCK_FILE` | 配置文件同目录 | 相对路径基于配置文件所在目录 |
| `COMPARTMENT_ID`, `AVAILABILITY_DOMAINS`, `SUBNET_ID`, `IMAGE_ID` | 自动 | 覆盖自动发现 |

## FAQ

### “Out of host capacity” 到底是什么意思？
你的主区域此刻没有空闲的免费 ARM 宿主机。不是配置错误，也不是配额问题，改请求参数没用。只有当别人释放了宿主机的那一刻，谁正在请求谁就赢 —— 所以脚本能赢过手动点“创建”。

### 要多久？
从几分钟到几周不等，完全取决于主区域。供应充足的区域往往一两次就成；中等紧张的区域一天左右比较现实（原作者实测约一天）；热门区域可能连续失败上千次。

### 请求得越快越好吗？
**不是，而且这是实测的**（来自原项目）：

| 间隔 | 每天真正的容量检查 | 被限流（浪费） | 浪费比例 |
|---|---|---|---|
| **120s** | **353 次** | 7 次 | 2% |
| 60s | 282 次 | 160 次 | **36%** |

间隔减半，真实尝试反而少了 20%。所以默认 120 秒。想自己实验，看 `oci-qarm --stats` 里的限流比例，而不是总次数。
本版本每轮只发 1 个请求（原版 2 个），同样的间隔下对限流器更友好。

### 可以去别的区域抢吗？
不行。Always Free 资源只能在租户的**主区域**创建，订阅其他区域创建的都按正常价格计费。

### 要不要指定 fault domain？
不要。本工具从不指定，让 Oracle 自己挑，命中率更高。

### 免费额度到底有多少？
截至 2026 年 6 月 15 日，ARM 为 **2 OCPU + 12 GB**（每月 1,500 OCPU 小时 + 9,000 GB 小时），由之前的 4 OCPU / 24 GB 减半，2026 年 8 月 18 日起执行。另有两台 `VM.Standard.E2.1.Micro`、200 GB 块存储、每月 10 TB 出站流量。

### 有办法立刻拿到吗？
升级为按量付费（PAYG）。付费 A1 是另一个资源池，竞争小得多，通常能立刻创建。PAYG 账户是否保留旧的 4/24 免费额度存在争议，别依赖它。

### 会重复创建吗？
不会。启动时、任何结果不确定（网络超时、502 等）后、以及每 30 次尝试都会检查已有实例；不确定的请求会用同一个幂等 token 重放，即使第一次其实成功了，Oracle 也只会返回同一台实例。

### 抢不到满配会降级吗？
**永远不会。** 要 2/12 就只给 2/12，否则什么都不建。临时缺货不值得换一台永久的小鸡。

## 踩过的坑（来自原项目，仍然适用）

- **用 systemd，不要用 `nohup`**。宿主机重启后 nohup 的进程不会回来。
- **不要用 `pgrep -f` 远程检查进程是否存活**，它会匹配到 SSH 命令自身。用 `systemctl is-active oci-qarm`。
- **每个租户只跑一个抢机进程**。两个循环互相抢只会触发更多 429。本版本用文件锁在单机上强制执行。
- **删除已有免费实例前三思**。在紧张的区域，放弃意味着重新排队；而 6 月减半后，旧的 4/24 实例一旦删除就无法按原规格重建。

## 开发

```bash
go vet ./... && go test -race ./...
```

测试包含：与官方 Python SDK 的签名对照、配置兼容性、以及一个模拟 OCI API 的完整抢机流程（容量不足 → 限流 → 502 幂等重放 → 成功 → 取 IP）。

## 许可

MIT。原版 bash 实现版权归 ethereaglehq 所有，见 [LICENSE](LICENSE)。
