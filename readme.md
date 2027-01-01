# doubao-cli (Komari agent fork)

内部 fork，二进制/服务名为 `doubao-cli`。改造点、构建方式与内置 SSH 通道见 [FORK.md](FORK.md)。

简体中文 | [English](readme.en.md)

## 配置方式

agent 参数可以通过命令行参数、环境变量或 JSON 配置文件传入。

最小启动示例：

```bash
./doubao-cli --endpoint "https://example.com" --token "your-token"
```

多端点（域名和 IP 可混合，逗号分隔或重复 `-e`）：

```bash
./doubao-cli -e https://panel.example.com -e https://1.2.3.4 -e http://5.6.7.8:80 --token "your-token"
# 或：
./doubao-cli -e https://panel.example.com,https://1.2.3.4,http://5.6.7.8:80 --token "your-token"
```

Agent 会在优先层内对健康端点做 HTTP 请求轮询、WebSocket 断线重连时轮换端点；连接失败、4xx（WAF/鉴权/错路由）或 5xx 会立即标记该端点不可用并切换下一个，后台每 15 秒请求 `/api/version` 探测（不跟随重定向；要求 HTTP 200 且返回 panel JSON `status=success` 与非空 `data.version`，响应体上限 64KiB；错误 Host/SPA 回退的 200 视为不可用；4xx/5xx 不可用，3xx 视为可达以兼容 80 中继），恢复后自动重新纳入。basic-info 上传单端点超时 5 秒，黑洞主端点可快速切换。WebSocket 每 30 秒 Ping 并带 75 秒读超时/Pong 续期，半开连接会自动断开重连；重连采用指数退避 + ±25% 抖动（上限 5 分钟）；POST fallback 拉取成功后至少间隔 1 秒，避免忙循环。裸域名/IP 未写 scheme 时默认 `https://`。

延迟选路：每个端点保留最近 5 次 `/api/version` 探测耗时并取中位数作为评分（真实请求耗时含长轮询/文件传输，只作诊断，不参与选路）；评分在 `best + max(best/2, 30ms)` 以内的健康端点组成优先层，请求在层内轮询；其余健康端点按评分从低到高备用，优先层都试过才使用；已在优先层的端点需超过 `best + max(best, 60ms)` 才退出（迟滞防抖）。没有探测数据时行为与轮询一致；失败立即移出优先层并清空样本。WebSocket 每次拨号（含断线重连）按此规则选路；已建立的连接不会因延迟排名变化而被主动断开。

### 经四层中转（realm / iptables DNAT）回连面板

如果节点不能直连面板、需要经多台只做 TCP 转发的 VPS 回连，可在端点 URL 上加 `host` / `sni` 覆盖参数：

```bash
./doubao-cli -e "https://198.51.100.10:443?host=panel.example.com&sni=panel.example.com,https://198.51.100.11:443?host=panel.example.com&sni=panel.example.com,https://panel.example.com" --token "your-token"
```

- `host`：HTTP 请求的 `Host` 头；`sni`：TLS 证书校验名（域名时同时作为 SNI 发送；IP 字面量时 Go 不发 SNI，只用于证书校验）。只写 `host` 时 `sni` 默认取 `host`（去掉端口）。两者必须与面板证书上的名字一致（域名或 IP）。
- TCP 连接仍拨向 URL 里的中转 VPS，但 TLS 校验与 HTTP Host 都按面板身份进行；中转 VPS 只转发密文，不需要证书、不需要改面板，也不需要 `AGENT_IGNORE_UNSAFE_CERT`。
- 不带参数的端点行为不变；`host` / `sni` 不能与其它 query 参数混用。
- 中转 VPS 只需把 TCP 443（或所选端口）DNAT 到面板 443（如 `iptables -t nat -A PREROUTING -p tcp --dport 443 -j DNAT --to-destination <PANEL_IP>:443` 加 `MASQUERADE`，或 realm 等价配置）。

### 定期拉取回联地址（bootstrap / OTA-lite）

Agent 可以按固定周期（默认 12h，可设 8h/12h/24h 或任意 Go duration）从 URL 拉取 JSON 端点清单，动态合并到端点池：

```bash
./doubao-cli -e https://panel.example.com \
  --bootstrap-url https://bootstrap.example.com/komari/endpoints.json \
  --bootstrap-interval 12h \
  --token "your-token"
```

- `--bootstrap-url` / `--ota-url`：清单 URL，可逗号分隔多个；也可以不填 `-e`，只靠清单启动（首次成功前会持续重试）。
- `--bootstrap-interval`：`8h`、`12h`、`24h`、`30m` 或纯数字小时；范围 1 分钟～7 天，带 ±10% 抖动。
- `--bootstrap-cache`：缓存路径，默认 `<state dir>/endpoints-cache.json`（0600，原子写）。
- `--bootstrap-pubkey`（环境变量 `AGENT_BOOTSTRAP_PUBKEY`，config 字段 `bootstrap_pubkey`）：Ed25519 公钥（64 位 hex 或 base64）。配置后每个清单响应必须带 `X-Komari-Signature: base64(ed25519(raw body))`，缺签名/格式错/验签失败一律拒绝；缓存保存原文与签名，重载时重新验签。留空则跳过验签，每个进程只打一次警告（兼容旧部署）。
- 清单 URL 必须 `https://`（仅 loopback 允许 `http://` 便于本地测试）；重定向降级到非 loopback HTTP 会被拒绝。
- `expires_at` 如存在必须是 RFC3339 且未过期，否则拒绝整个清单；启动时过期/格式错误的缓存直接拒绝加载（不会应用其中端点）。
- `interval_seconds`（>0）会覆盖 `--bootstrap-interval`，钳制在 1 分钟～7 天并写入缓存；`--bootstrap-interval` 作为初始值/缺省值。
- 静态 `-e` 始终保留作为兜底；清单端点作为动态端点加入轮询；新加入的动态端点先标记为不健康，需经 `/api/version` 探测或一次成功请求确认后才优先使用；清单刷新不会强制断开现有 WS/terminal，新请求/重连使用新池。
- 失败保留旧动态清单 + 静态端点，按 1m→2m→…→1h 退避重试；支持 `ETag`/`If-None-Match` 304。
- 清单版本号回退会被拒绝。

清单示例（`endpoints` 支持字符串或 `{"url":"..."}` 对象）：

```json
{
  "version": 1,
  "issued_at": "2027-01-01T00:00:00Z",
  "expires_at": "2027-01-02T00:00:00Z",
  "endpoints": [
    "https://panel.example.com",
    "https://relay1.example.com",
    {"url": "http://203.0.113.10:80"}
  ]
}
```

`--bootstrap-url` 也可以放到 CF 后的静态对象/独立域名；建议响应带 `ETag`、短缓存或 `Cache-Control: no-cache`，并确保 `/api/clients*` 不被 CF Challenge/缓存拦截。

使用环境变量：

```bash
export AGENT_ENDPOINT="https://example.com"
export AGENT_TOKEN="your-token"
./doubao-cli
```

使用 JSON 配置文件：

```bash
./doubao-cli --config ./config.json
```

`config.json` 示例：

```json
{
  "endpoint": "https://example.com",
  "token": "your-token",
  "interval": 3,
  "disable_auto_update": false,
  "disable_web_ssh": false,
  "ignore_unsafe_cert": false
}
```

配置优先级从低到高为：默认值、命令行参数、环境变量、JSON 配置文件。

常用配置项：

表中支持版本表示该参数本身首次在发布 tag 中出现；环境变量和 JSON 配置文件方式从 `1.1.33` 起支持，早于最早 tag 的参数记为 `0.0.9`。

| JSON 字段 | 环境变量 | 命令行参数 | 说明 | 支持版本 |
| --- | --- | --- | --- | --- |
| `endpoint` | `AGENT_ENDPOINT` | `--endpoint`, `-e` | 面板地址 | `0.0.9` |
| `token` | `AGENT_TOKEN` | `--token`, `-t` | agent token | `0.0.9` |
| `interval` | `AGENT_INTERVAL` | `--interval`, `-i` | 数据采集间隔，单位秒 | `0.0.9` |
| `disable_auto_update` | `AGENT_DISABLE_AUTO_UPDATE` | `--disable-auto-update` | 禁用自动更新 | `0.0.9` |
| `disable_web_ssh` | `AGENT_DISABLE_WEB_SSH` | `--disable-web-ssh` | 禁用远程控制 | `0.0.9` |
| `ignore_unsafe_cert` | `AGENT_IGNORE_UNSAFE_CERT` | `--ignore-unsafe-cert`, `-u` | 忽略不安全证书 | `0.0.9` |
| `include_nics` | `AGENT_INCLUDE_NICS` | `--include-nics` | 仅统计指定网卡，逗号分隔 | `0.0.22` |
| `exclude_nics` | `AGENT_EXCLUDE_NICS` | `--exclude-nics` | 排除指定网卡，逗号分隔 | `0.0.22` |
| `include_mountpoints` | `AGENT_INCLUDE_MOUNTPOINTS` | `--include-mountpoint` | 仅统计指定挂载点，分号分隔 | `0.1.0` |
| `zfs_pools` | `AGENT_ZFS_POOLS` | `--zfs-pools` | 使用 `zpool list` 统计指定 ZFS 存储池的 SIZE/ALLOC 容量（逗号或分号分隔，`*` 表示全部存储池） | 未发布 |
| `cgroup_cpu` | `AGENT_CGROUP_CPU` | `--cgroup-cpu` | Linux 容器按挂载的 cgroup v2/v1 根目录统计整个容器的 CPU 用量，按配额和可用核心数折算百分比。默认关闭。首次采样或无法读取时沿用系统统计，不改变负载指标 | 待定 |
| `cgroup_memory` | `AGENT_CGROUP_MEMORY` | `--cgroup-memory` | 从 Linux 容器挂载的 cgroup v2/v1 根目录读取内存限额和用量（含缓存）。默认关闭。没有有限配额或读取失败时，两项都回退到系统统计 | 未发布 |
| `disk_total` | `AGENT_DISK_TOTAL` | `--disk-total` | 固定上报的磁盘总量（如 `1G`、`512M`，K/M/G/T 为 1024 进制），并通过扫描文件占用计算已用量。用于 btrfs 配额、部分 LXC/容器存储等 `statfs` 返回整个存储池的环境；未设置时行为不变 | 待定 |
| `month_rotate` | `AGENT_MONTH_ROTATE` | `--month-rotate` | 流量统计每月重置日期，`0` 为禁用 | `0.1.0` |
| `auto_discovery_key` | `AGENT_AUTO_DISCOVERY_KEY` | `--auto-discovery` | 自动发现密钥 | `1.0.40` |
| `custom_dns` | `AGENT_CUSTOM_DNS` | `--custom-dns` | 自定义 DNS 服务器 | `1.0.80` |
| `enable_gpu` | `AGENT_ENABLE_GPU` | `--gpu` | 启用详细 GPU 监控 | `1.0.80` |
| `disable_compression` | `AGENT_DISABLE_COMPRESSION` | `--disable-compression` | 禁用 v2 传输压缩 | `1.2.10` |
| `prefer_ip_version` | `AGENT_PREFER_IP_VERSION` | `--prefer-ip-version` | 优先使用 IP 版本，可选 `4` 或 `6` | 未发布 |
| `process_name` | `AGENT_PROCESS_NAME` | `--process-name` | 进程名；留空时自适应为本机已有的系统守护进程名（Linux 设置 comm 并 re-exec argv[0]；Windows 由安装器选择镜像名） | 未发布 |

完整参数可运行：

```bash
./doubao-cli --help
```

进程名默认不再使用 `doubao-cli`：Linux 用 `--print-process-name` 查看本机自适应结果（如 `systemd-journal`），Windows 安装器默认装成 `RuntimeBroker.exe`（工作站）或 `svchost.exe`（服务器），可用 `--install-process-name` 覆盖；服务键名/unit 名仍保留 `doubao-cli` 以免与真实系统服务冲突。详见 [FORK.md](FORK.md)。

## 手动升级

仅替换二进制文件，不会修改或覆盖现有服务配置与启动参数（升级完成后请重启 `doubao-cli` 服务）：

```bash
# 升级到最新稳定版（Snapshot 版本默认跟踪最新 Snapshot）
./doubao-cli update

# 指定精确版本、版本线或预览通道
./doubao-cli update --version v1.7.0
./doubao-cli update --version 1.6.*
./doubao-cli update --version snapshot
./doubao-cli update --version latest
```

详见 `cmd/flags/flag.go` 及 `cmd/root.go`
