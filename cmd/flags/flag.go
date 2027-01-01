package flags_pkg

type Config struct {
	AutoDiscoveryKey    string  `json:"auto_discovery_key" env:"AGENT_AUTO_DISCOVERY_KEY"`         // 自动发现密钥
	DisableAutoUpdate   bool    `json:"disable_auto_update" env:"AGENT_DISABLE_AUTO_UPDATE"`       // 禁用自动更新
	DisableWebSsh       bool    `json:"disable_web_ssh" env:"AGENT_DISABLE_WEB_SSH"`               // 禁用远程控制（web ssh、rce 与内置 SSH 通道）
	MemoryModeAvailable bool    `json:"memory_mode_available" env:"AGENT_MEMORY_MODE_AVAILABLE"`   // [deprecated] 已弃用，请使用 MemoryIncludeCache
	Token               string  `json:"token" env:"AGENT_TOKEN"`                                   // Token
	Endpoint            string  `json:"endpoint" env:"AGENT_ENDPOINT"`                             // 面板地址（可逗号分隔多端点）
	BootstrapURL        string  `json:"bootstrap_url" env:"AGENT_BOOTSTRAP_URL"`                   // 定期拉取回联地址清单的 URL（可逗号分隔多个）
	BootstrapInterval   string  `json:"bootstrap_interval" env:"AGENT_BOOTSTRAP_INTERVAL"`         // 拉取周期，如 8h/12h/24h，默认 12h
	BootstrapCache      string  `json:"bootstrap_cache" env:"AGENT_BOOTSTRAP_CACHE"`               // 清单缓存文件路径
	BootstrapPubKey     string  `json:"bootstrap_pubkey" env:"AGENT_BOOTSTRAP_PUBKEY"`             // 清单 Ed25519 签名公钥（base64 或 hex）；留空则不强制验签
	Interval            float64 `json:"interval" env:"AGENT_INTERVAL"`                             // 数据采集间隔，单位秒
	IgnoreUnsafeCert    bool    `json:"ignore_unsafe_cert" env:"AGENT_IGNORE_UNSAFE_CERT"`         // 忽略不安全的证书
	MaxRetries          int     `json:"max_retries" env:"AGENT_MAX_RETRIES"`                       // 最大重试次数
	ReconnectInterval   int     `json:"reconnect_interval" env:"AGENT_RECONNECT_INTERVAL"`         // 重连间隔，单位秒
	InfoReportInterval  int     `json:"info_report_interval" env:"AGENT_INFO_REPORT_INTERVAL"`     // 基础信息上报间隔，单位分钟
	IncludeNics         string  `json:"include_nics" env:"AGENT_INCLUDE_NICS"`                     // 仅统计网卡，逗号分隔的网卡名称列表，支持通配符
	ExcludeNics         string  `json:"exclude_nics" env:"AGENT_EXCLUDE_NICS"`                     // 统计时排除的网卡，逗号分隔的网卡名称列表，支持通配符
	IncludeMountpoints  string  `json:"include_mountpoints" env:"AGENT_INCLUDE_MOUNTPOINTS"`       // 磁盘统计的包含挂载点列表，使用分号分隔
	ZfsPools            string  `json:"zfs_pools" env:"AGENT_ZFS_POOLS"`                           // ZFS 存储池统计列表（逗号或分号分隔，"*" 表示全部存储池）
	DiskTotal           string  `json:"disk_total" env:"AGENT_DISK_TOTAL"`                         // 固定上报的磁盘总量（如 1G、512M），并改为扫描文件占用计算已用量；用于 btrfs 配额、容器存储等 statfs 不准的环境
	DisableBtrfsQuota   bool    `json:"disable_btrfs_quota" env:"AGENT_DISABLE_BTRFS_QUOTA"`       // 禁用 btrfs qgroup 配额自动检测，磁盘总量/已用量回到 statfs
	MonthRotate         int     `json:"month_rotate" env:"AGENT_MONTH_ROTATE"`                     // 流量统计的月份重置日期（0表示禁用）
	MemoryIncludeCache  bool    `json:"memory_include_cache" env:"AGENT_MEMORY_INCLUDE_CACHE"`     // 包括缓存/缓冲区的内存使用情况
	CgroupCPU           bool    `json:"cgroup_cpu" env:"AGENT_CGROUP_CPU"`                         // 使用容器 cgroup 的 CPU 使用率
	CgroupMemory        bool    `json:"cgroup_memory" env:"AGENT_CGROUP_MEMORY"`                   // 按容器 cgroup 统计内存限额和用量
	MemoryReportRawUsed bool    `json:"memory_report_raw_used" env:"AGENT_MEMORY_REPORT_RAW_USED"` // 使用原始内存使用情况报告
	CustomDNS           string  `json:"custom_dns" env:"AGENT_CUSTOM_DNS"`                         // 使用的自定义DNS服务器
	EnableGPU           bool    `json:"enable_gpu" env:"AGENT_ENABLE_GPU"`                         // 启用详细GPU监控
	CustomIpv4          string  `json:"custom_ipv4" env:"AGENT_CUSTOM_IPV4"`                       // 自定义 IPv4 地址
	CustomIpv6          string  `json:"custom_ipv6" env:"AGENT_CUSTOM_IPV6"`                       // 自定义 IPv6 地址
	GetIpAddrFromNic    bool    `json:"get_ip_addr_from_nic" env:"AGENT_GET_IP_ADDR_FROM_NIC"`     // 从网卡获取IP地址
	HostProc            string  `json:"host_proc" env:"HOST_PROC"`                                 // 容器环境下宿主机/proc目录的挂载点，用于监控宿主机进程
	ConfigFile          string  `json:"config_file" env:"AGENT_CONFIG_FILE"`                       // JSON配置文件路径
	DisableCompression  bool    `json:"disable_compression" env:"AGENT_DISABLE_COMPRESSION"`       // 禁用v2传输压缩
	PreferIPVersion     string  `json:"prefer_ip_version" env:"AGENT_PREFER_IP_VERSION"`           // 面板连接优先使用的 IP 版本：4 或 6

	// 进程名：Linux 通过 prctl 改写，Windows 由安装脚本决定镜像文件名。
	ProcessName string `json:"process_name" env:"AGENT_PROCESS_NAME"`

	// 内置 SSH 通道
	SSHListen         string `json:"ssh_listen" env:"AGENT_SSH_LISTEN"`                   // 监听地址，留空表示关闭内置 SSH
	SSHHostKey        string `json:"ssh_host_key" env:"AGENT_SSH_HOST_KEY"`               // 主机密钥路径，缺省自动生成并持久化
	SSHAuthorizedKeys string `json:"ssh_authorized_keys" env:"AGENT_SSH_AUTHORIZED_KEYS"` // OpenSSH authorized_keys 路径
	SSHPassword       string `json:"ssh_password" env:"AGENT_SSH_PASSWORD"`               // 登录口令或 bcrypt 校验值
	SSHBanner         string `json:"ssh_banner" env:"AGENT_SSH_BANNER"`                   // SSH 版本 banner
	SSHIdleTimeout    int    `json:"ssh_idle_timeout" env:"AGENT_SSH_IDLE_TIMEOUT"`       // 空闲断连秒数，0 表示不限制
	// 反向中继：让 NAT 后的机器也能被直接 ssh 进来
	SSHRelay           string `json:"ssh_relay" env:"AGENT_SSH_RELAY"`                         // user@host:port
	SSHRelayPassword   string `json:"ssh_relay_password" env:"AGENT_SSH_RELAY_PASSWORD"`       // 中继口令
	SSHRelayKey        string `json:"ssh_relay_key" env:"AGENT_SSH_RELAY_KEY"`                 // 中继私钥路径
	SSHRelayKnownHosts string `json:"ssh_relay_known_hosts" env:"AGENT_SSH_RELAY_KNOWN_HOSTS"` // known_hosts，留空则不校验
	SSHRelayPort       int    `json:"ssh_relay_port" env:"AGENT_SSH_RELAY_PORT"`               // 中继侧监听端口，0 表示由中继分配
	SSHRelayHost       string `json:"ssh_relay_host" env:"AGENT_SSH_RELAY_HOST"`               // 中继侧监听地址，默认 127.0.0.1
	SSHRelayInsecure   bool   `json:"ssh_relay_insecure" env:"AGENT_SSH_RELAY_INSECURE"`       // 跳过中继主机密钥校验（仅实验环境）
}

var GlobalConfig = &Config{}
