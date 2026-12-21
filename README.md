# hdu-srun-login

杭州电子科技大学校园网自动登录工具，支持 Windows、Linux 和 macOS。程序定期检查深澜（SRun）登录状态，确认离线后自动登录。

从 v3.0 升级时可保留原配置。先停止服务，替换原路径下的可执行文件，再启动服务。v4.0 直接访问教学区和生活区的内网 IPv4，绕过认证域名的 DNS 解析。如果校园网可能在 Wi-Fi 和网线之间切换，建议显式启用 `interface_mode: auto` 和 `network_detection: true`。

## 快速开始

1. 从 [Releases](https://github.com/AsakiRain/hdu-srun-login/releases/latest) 下载对应系统和架构的程序，重命名为 `hdu-srun-login`，Windows 保留 `.exe` 后缀。Linux 和 macOS 先执行 `chmod +x ./hdu-srun-login`。
2. 在程序目录创建 `config.yaml`，填入校园网账号和密码。配置文件含明文密码，请限制读取权限。
3. 在该目录运行下方命令。先用 `--once` 检查一次，离线时会实际登录。去掉该参数即可持续运行。

适合笔记本的配置如下。此配置启用多网卡探测和网络变化检测，并关闭定时注销。

```yaml
username: "你的账号"
password: "你的密码"
interface_mode: auto
network_detection: true
check_interval: 30s
refresh_interval: 0s
```

| 操作 | Windows PowerShell | Linux / macOS |
| --- | --- | --- |
| 检查一次 | `.\hdu-srun-login.exe --once` | `./hdu-srun-login --once` |
| 持续运行 | `.\hdu-srun-login.exe` | `./hdu-srun-login` |

前台运行默认读取当前目录的 `config.yaml`。也可用 `--config` 指定 YAML 或 JSON 文件。更多选项见[配置示例](internal/service/config.example.yaml)和 `--help`。下文的默认值指省略字段时的行为。

## 如何选择网卡和区域

每轮检查都会重新选路。先用 `interface_mode` 决定探测范围。

| 模式 | 探测范围 | 多个结果可用时 |
| --- | --- | --- |
| `system` | 由系统路由决定出口 | 沿用系统路由 |
| `auto` | 所有已启用且有可用 IPv4 的非回环网卡，包括 VPN 和虚拟网卡 | 优先选接口索引较小的网卡 |
| `manual` | 仅探测 `bind_interfaces` 列出的网卡 | 优先选列表中靠前的网卡 |

省略模式时，非空的 `bind_interfaces` 会启用 `manual`，否则使用 `system`。下面的配置只探测两张网卡，优先使用以太网。请按本机网卡名称修改。

```yaml
interface_mode: manual
bind_interfaces: ["以太网", "WLAN"]
```

程序并行请求两个入口的 `/cgi-bin/rad_user_info`。收到有效的 SRun 状态响应就算入口可用，包括明确的未登录响应。HTML 拦截页、重定向和 HTTP 错误均不算可用。

| 教学区 `login_ip`（192.168.112.30） | 生活区 `portal_ip`（192.168.112.97） | 本轮选择 |
| --- | --- | --- |
| 可用 | 不可用 | 教学区 |
| 可用 | 可用 | 生活区 |
| 不可用 | 可用 | 生活区，并记录警告 |
| 不可用 | 不可用 | 跳过此路径 |

`auto` 和 `manual` 按每个网卡的源 IPv4 分别判断区域。若不同网卡指向不同区域，程序记录警告，只在优先级最高的可用网卡上查询状态和认证。绑定失败不会回退到系统路由。

学校更换入口后，可单独覆盖 `login_ip` 或 `portal_ip`。所有探测共享 `probe_timeout`（默认 5 秒）。选定入口后，状态查询另有 `status_timeout`（默认 5 秒）。请求通过 HTTP 直连，不使用环境代理，仍受路由、TUN 和防火墙影响。

## 什么时候检查，什么时候登录

**检查共用一个定时器。** 每次检查结束后重新计时。假设间隔是 30 秒，网络变化让原定第 30 秒的检查提前到第 11 秒完成，下次定时检查就在第 41 秒。

| 配置项 | 默认值 | 作用 |
| --- | --- | --- |
| `check_interval` | `2m` | 正常检查结束后，等待多久再查 |
| `unreachable_interval` | `10m` | 所有入口均不可达时，等待多久再查 |
| `network_detection` | `false` | 开启后，网络变化可以提前触发检查 |
| `network_poll_interval` | `2s` | 读取本机网卡快照的间隔，不访问认证服务器 |
| `network_debounce` | `1s` | 连续变化时，从最后一次有效通知开始等待 |
| `network_min_interval` | `10s` | 防抖结束时，距上次检查结束不足此间隔的事件直接丢弃，不补查 |
| `refresh_interval` | `6h` | 定时主动注销再登录。只想掉线后重登时设为 `0s` |

**所有入口均不可达时有一个例外。** 收到有效网络事件后，只等防抖结束就重新探测，跳过 `network_min_interval`。因此从家里回到校园网后无需等满 10 分钟。

Windows 会关注 IPv4 接口上下线、地址、前缀、网关变化，以及联网状态变为本地或受限。单独的信号强度、协商速率、跃点数变化或恢复 Internet 访问不会触发检查。

**登录单独限频。** 状态接口返回 `not_online_error` 才触发自动登录。其他未知状态只记错误。默认退避序列可在配置中修改。

```yaml
login_backoff: ["30s", "1m", "2m", "4m", "8m", "10m"]
```

登录失败或冷却期间再次确认离线时，只安排一次重试。假设第 0 秒登录失败，第 10、20 秒都查到离线，仍在第 30 秒复查，确认离线才重登。提前确认在线或所有入口不可达时，取消这次重试。

连续尝试使用下一档间隔，到末项后重复。查到在线才重置退避，首项仍是两次登录的最短间隔。定时刷新也受限频保护。重启进程会清空退避记录，`--once` 不等待重试。

## 安装服务与排查

先退出前台进程。用管理员或 root 权限依次运行 `install`、`start`，例如 Windows 下执行 `.\hdu-srun-login.exe install` 和 `.\hdu-srun-login.exe start`。默认注册当前可执行文件，使用同目录的 `config.yaml`。文件不存在时，安装程序会生成示例，启动前请填好账号密码。

- 服务命令包括 `status`、`stop`、`restart` 和 `uninstall`。修改配置后执行 `restart`。
- 日志路径由 `log.log_file` 指定，相对路径以程序目录为准。先看 `Probe` 和 `Selected interface` 确认选路，再看 `Status check` 和 `Login cooldown` 判断是否需要登录或仍在冷却。分享日志前请遮盖网络地址。

## 从源码构建

使用 Go 1.25.1 或更高版本，在仓库根目录执行 `go test ./...` 和 `go build .`。跨平台构建脚本为 [PowerShell](build_cross_platform.ps1) 和 [Bash](build_cross_platform.sh)。

基于 [srun-login-go](https://github.com/bread-ovO/srun-login-go) 开发，采用 MIT 许可证。
