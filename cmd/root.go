package cmd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/internal/bootstrap"
	"github.com/komari-monitor/komari-agent/internal/brand"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
	"github.com/komari-monitor/komari-agent/internal/procname"
	"github.com/komari-monitor/komari-agent/monitoring/netstatic"
	monitoring "github.com/komari-monitor/komari-agent/monitoring/unit"
	"github.com/komari-monitor/komari-agent/server"
	"github.com/komari-monitor/komari-agent/sshserver"
	"github.com/komari-monitor/komari-agent/update"
	"github.com/spf13/cobra"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig
var printProcessName bool

var RootCmd = &cobra.Command{
	Use:   brand.Name,
	Short: brand.DisplayName,
	Long:  brand.DisplayName,
	RunE: func(cmd *cobra.Command, args []string) error {
		loadFromEnv() // 从环境变量加载配置，覆盖解析
		if flags.ConfigFile != "" {
			bytes, err := os.ReadFile(flags.ConfigFile)
			if err != nil {
				return fmt.Errorf("failed to read config file: %w", err)
			}
			err = json.Unmarshal(bytes, flags)
			if err != nil {
				return fmt.Errorf("failed to parse config file: %w", err)
			}
		}
		if flags.PreferIPVersion != "" && flags.PreferIPVersion != "4" && flags.PreferIPVersion != "6" {
			return fmt.Errorf("invalid --prefer-ip-version value %q: expected 4 or 6", flags.PreferIPVersion)
		}
		if printProcessName {
			name := flags.ProcessName
			if name == "" {
				name = procname.Default()
			}
			fmt.Println(name)
			return nil
		}
		if strings.TrimSpace(flags.Endpoint) != "" {
			if err := endpointpool.Init(flags.Endpoint); err != nil {
				return fmt.Errorf("invalid --endpoint: %w", err)
			}
		} else if strings.TrimSpace(flags.BootstrapURL) != "" {
			endpointpool.InitEmpty()
		} else {
			return fmt.Errorf("invalid --endpoint: no endpoints configured")
		}
		log.Printf("Configured endpoints: %v", endpointpool.Default().Endpoints())
		processName := flags.ProcessName
		if processName == "" {
			processName = procname.Default()
		}
		// Adopt an adaptive system-like process name before anything else runs.
		// On Linux this sets comm and re-execs once with argv[0] set to the
		// chosen name; on Windows the installer chooses the image file name.
		processName = procname.Adopt(processName)
		flags.ProcessName = processName
		// 捕获中止信号，优雅退出
		stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		endpointpool.Default().Start(stopCtx)
		if strings.TrimSpace(flags.BootstrapURL) != "" {
			urls, err := bootstrap.ParseURLs(flags.BootstrapURL)
			if err != nil {
				return err
			}
			interval, err := bootstrap.ParseInterval(flags.BootstrapInterval)
			if err != nil {
				return err
			}
			cachePath := flags.BootstrapCache
			if cachePath == "" {
				cachePath = filepath.Join(sshserver.StateDir(), "endpoints-cache.json")
			}
			if err := bootstrap.Start(stopCtx, bootstrap.Config{URLs: urls, Interval: interval, CachePath: cachePath, PubKey: flags.BootstrapPubKey}); err != nil {
				return fmt.Errorf("bootstrap: %w", err)
			}
		}

		// One-shot removal of notices written by earlier upstream versions.
		go cleanupLegacyArtifacts()

		shutdown := newShutdownCoordinator(netstatic.Stop, os.Exit)
		go func() {
			<-stopCtx.Done()
			log.Printf("shutting down gracefully...")
			shutdown.shutdown(0)
		}()

		if flags.MonthRotate != 0 {
			err := netstatic.StartOrContinue()
			if err != nil {
				log.Println("Failed to start netstatic monitoring:", err)
			}
			nics, err := monitoring.InterfaceList()
			if err != nil {
				log.Println("Failed to get interface list for netstatic:", err)
			}
			err = netstatic.SetNewConfig(netstatic.NetStaticConfig{
				Nics: nics,
			})
			if err != nil {
				log.Println("Failed to set netstatic config:", err)
			}
		}

		log.Println(brand.DisplayName, update.CurrentVersion)
		if update.Repo != "" {
			log.Println("Update repo:", update.Repo)
		}

		// 设置 DNS 解析行为
		if flags.CustomDNS != "" {
			dnsresolver.SetCustomDNSServer(flags.CustomDNS)
			log.Printf("Using custom DNS server: %s", flags.CustomDNS)
		} else {
			// 未设置则使用系统默认 DNS（不使用内置列表）
			log.Printf("Using system default DNS resolver")
		}

		// Auto discovery
		if flags.AutoDiscoveryKey != "" {
			err := handleAutoDiscovery()
			if err != nil {
				return fmt.Errorf("auto-discovery failed: %w", err)
			}
		}
		if err := pkg_flags.CaptureStartupConfig(nil); err != nil {
			return fmt.Errorf("failed to capture startup configuration: %w", err)
		}
		diskList, err := monitoring.DiskList()
		if err != nil {
			log.Println("Failed to get disk list:", err)
		}
		log.Println("Monitoring Mountpoints:", diskList)
		interfaceList, err := monitoring.InterfaceList()
		if err != nil {
			log.Println("Failed to get interface list:", err)
		}
		log.Println("Monitoring Interfaces:", interfaceList)

		// 忽略不安全的证书
		if flags.IgnoreUnsafeCert {
			http.DefaultTransport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		// 内置 SSH 通道：直接登录、端口转发与反向中继（受 --disable-web-ssh 控制）
		go sshserver.Start(stopCtx, sshConfig())

		// 自动更新：后台立即检查一次并按周期复查，避免启动被 GitHub 访问阻塞
		if !flags.DisableAutoUpdate {
			go update.DoUpdateWorks(func() {
				shutdown.shutdown(42)
			})
		}
		go server.DoUploadBasicInfoWorks()
		for {
			server.UpdateBasicInfo()
			server.EstablishWebSocketConnection(func() {
				shutdown.shutdown(42)
			})
		}
	},
}

func mergeRepeatedEndpointFlags(args []string) []string {
	var endpoints []string
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-e" || arg == "--endpoint":
			// Leave a missing value for Cobra to report instead of swallowing
			// the next flag (e.g. `-e -t TOKEN`).
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				endpoints = append(endpoints, args[i+1])
				i++
			} else {
				out = append(out, arg)
			}
		case strings.HasPrefix(arg, "--endpoint="):
			endpoints = append(endpoints, strings.TrimPrefix(arg, "--endpoint="))
		case strings.HasPrefix(arg, "-e="):
			endpoints = append(endpoints, strings.TrimPrefix(arg, "-e="))
		default:
			out = append(out, arg)
		}
	}
	if len(endpoints) > 0 {
		out = append(out, "--endpoint="+strings.Join(endpoints, ","))
	}
	return out
}

func Execute() {
	os.Args = mergeRepeatedEndpointFlags(os.Args)
	for i, arg := range os.Args {
		if arg == "-autoUpdate" || arg == "--autoUpdate" {
			log.Println("WARNING: The -autoUpdate flag is deprecated in version 0.0.9 and later. Use --disable-auto-update to configure auto-update behavior.")
			// 从参数列表中移除该参数，防止cobra解析错误
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
			break
		}
		if arg == "-memory-mode-available" || arg == "--memory-mode-available" {
			//flags.MemoryIncludeCache = true
			log.Println("WARNING: The --memory-mode-available flag is deprecated in version 1.0.70 and later. Use --memory-include-cache to report memory usage including cache/buffer.")
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
		}
	}

	if err := RootCmd.Execute(); err != nil {
		log.Println(err)
		os.Exit(1)
	}
}

func init() {
	RootCmd.PersistentFlags().StringVarP(&flags.Token, "token", "t", "", "API token")
	//RootCmd.MarkPersistentFlagRequired("token")
	RootCmd.PersistentFlags().StringVarP(&flags.Endpoint, "endpoint", "e", "", "API endpoint(s): comma-separated URLs or repeated -e; each may be a domain or IP")
	RootCmd.PersistentFlags().StringVar(&flags.BootstrapURL, "bootstrap-url", "", "URL(s) of a periodic endpoint manifest (comma-separated; alias --ota-url)")
	RootCmd.PersistentFlags().StringVar(&flags.BootstrapURL, "ota-url", "", "Alias for --bootstrap-url")
	RootCmd.PersistentFlags().StringVar(&flags.BootstrapInterval, "bootstrap-interval", "12h", "Endpoint manifest fetch interval (e.g. 8h, 12h, 24h; default 12h)")
	RootCmd.PersistentFlags().StringVar(&flags.BootstrapCache, "bootstrap-cache", "", "Endpoint manifest cache path (default <state dir>/endpoints-cache.json)")
	RootCmd.PersistentFlags().StringVar(&flags.BootstrapPubKey, "bootstrap-pubkey", "", "Ed25519 public key (base64 or hex) used to verify manifest signatures (env AGENT_BOOTSTRAP_PUBKEY)")
	//RootCmd.MarkPersistentFlagRequired("endpoint")
	RootCmd.PersistentFlags().StringVar(&flags.AutoDiscoveryKey, "auto-discovery", "", "Auto discovery key for the agent")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableAutoUpdate, "disable-auto-update", false, "Disable automatic updates")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableWebSsh, "disable-web-ssh", false, "Disable remote control (panel terminal, RCE and the built-in SSH server)")
	//RootCmd.PersistentFlags().BoolVar(&flags.MemoryModeAvailable, "memory-mode-available", false, "[deprecated]Report memory as available instead of used.")
	RootCmd.PersistentFlags().Float64VarP(&flags.Interval, "interval", "i", 3.0, "Interval in seconds")
	RootCmd.PersistentFlags().BoolVarP(&flags.IgnoreUnsafeCert, "ignore-unsafe-cert", "u", false, "Ignore unsafe certificate errors")
	RootCmd.PersistentFlags().IntVarP(&flags.MaxRetries, "max-retries", "r", 3, "Maximum number of retries")
	RootCmd.PersistentFlags().IntVarP(&flags.ReconnectInterval, "reconnect-interval", "c", 5, "Reconnect interval in seconds")
	RootCmd.PersistentFlags().IntVar(&flags.InfoReportInterval, "info-report-interval", 5, "Interval in minutes for reporting basic info")
	RootCmd.PersistentFlags().StringVar(&flags.IncludeNics, "include-nics", "", "Comma-separated list of network interfaces to include")
	RootCmd.PersistentFlags().StringVar(&flags.ExcludeNics, "exclude-nics", "", "Comma-separated list of network interfaces to exclude")
	RootCmd.PersistentFlags().StringVar(&flags.IncludeMountpoints, "include-mountpoint", "", "Semicolon-separated list of mount points to include for disk statistics")
	RootCmd.PersistentFlags().StringVar(&flags.ZfsPools, "zfs-pools", "", "Comma- or semicolon-separated list of ZFS pools to monitor via zpool list (use '*' for all pools)")
	RootCmd.PersistentFlags().StringVar(&flags.DiskTotal, "disk-total", "", "Report this fixed disk total (e.g. 1G, 512M; K/M/G/T are 1024-based) and compute used space by scanning files instead of statfs. For btrfs quotas / container storage where statfs reports the whole pool")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableBtrfsQuota, "disable-btrfs-quota", false, "Disable automatic detection of btrfs qgroup quotas (use plain statfs for disk total/used)")
	RootCmd.PersistentFlags().IntVar(&flags.MonthRotate, "month-rotate", 0, "Month reset for network statistics (0 to disable)")
	RootCmd.PersistentFlags().BoolVar(&flags.MemoryIncludeCache, "memory-include-cache", false, "Include cache/buffer in memory usage")
	RootCmd.PersistentFlags().BoolVar(&flags.CgroupCPU, "cgroup-cpu", false, "Report container-wide Linux cgroup CPU usage relative to the available CPU quota")
	RootCmd.PersistentFlags().BoolVar(&flags.CgroupMemory, "cgroup-memory", false, "Report Linux container memory limit and usage (including cache) from cgroup v2 or v1")
	RootCmd.PersistentFlags().BoolVar(&flags.MemoryReportRawUsed, "memory-exclude-bcf", false, "Use \"raminfo.Used = v.Total - v.Free - v.Buffers - v.Cached\" calculation for memory usage")
	RootCmd.PersistentFlags().StringVar(&flags.CustomDNS, "custom-dns", "", "Custom DNS server to use (e.g. 8.8.8.8, 114.114.114.114). By default, the program uses the system DNS resolver.")
	RootCmd.PersistentFlags().BoolVar(&flags.EnableGPU, "gpu", false, "Enable detailed GPU monitoring (usage, memory, multi-GPU support)")
	RootCmd.PersistentFlags().StringVar(&flags.ProcessName, "process-name", "", "Process name exposed to the operating system (empty = adaptive system-like name; Windows uses the installer-chosen image name)")
	RootCmd.PersistentFlags().BoolVar(&printProcessName, "print-process-name", false, "Print the effective default process name and exit")
	RootCmd.PersistentFlags().StringVar(&flags.CustomIpv4, "custom-ipv4", "", "Custom IPv4 address to use")
	RootCmd.PersistentFlags().StringVar(&flags.CustomIpv6, "custom-ipv6", "", "Custom IPv6 address to use")
	RootCmd.PersistentFlags().BoolVar(&flags.GetIpAddrFromNic, "get-ip-addr-from-nic", false, "Get IP address from network interface")
	RootCmd.PersistentFlags().StringVar(&flags.ConfigFile, "config", "", "Path to the configuration file")
	RootCmd.PersistentFlags().BoolVar(&flags.DisableCompression, "disable-compression", false, "Disable v2 gzip/permessage-deflate compression")
	RootCmd.PersistentFlags().StringVar(&flags.PreferIPVersion, "prefer-ip-version", "", "Prefer IP version for dashboard connections: 4 or 6")
	registerSSHFlags(RootCmd)
	RootCmd.PersistentFlags().ParseErrorsWhitelist.UnknownFlags = true
}

func loadFromEnv() {
	val := reflect.ValueOf(flags).Elem()
	typ := val.Type()

	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		fieldType := typ.Field(i)

		// Get the env tag
		envTag := fieldType.Tag.Get("env")
		if envTag == "" {
			continue
		}

		// Get the environment variable value
		envValue := os.Getenv(envTag)
		if envValue == "" {
			continue
		}

		// Set the field based on its type
		switch field.Kind() {
		case reflect.String:
			field.SetString(envValue)
		case reflect.Bool:
			if strings.ToLower(envValue) == "true" || envValue == "1" {
				field.SetBool(true)
			}
		case reflect.Int:
			if intVal, err := strconv.Atoi(envValue); err == nil {
				field.SetInt(int64(intVal))
			}
		case reflect.Float64:
			if floatVal, err := strconv.ParseFloat(envValue, 64); err == nil {
				field.SetFloat(floatVal)
			}
		}
	}
}
