package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
	"github.com/komari-monitor/komari-agent/internal/securefile"
	"github.com/komari-monitor/komari-agent/utils"
)

// AutoDiscoveryConfig 自动发现配置结构体
type AutoDiscoveryConfig struct {
	UUID  string `json:"uuid"`
	Token string `json:"token"`
}

// RegisterRequest 注册请求结构体
type RegisterRequest struct {
	Key string `json:"key"`
}

// RegisterResponse 注册响应结构体
type RegisterResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Data    struct {
		UUID  string `json:"uuid"`
		Token string `json:"token"`
	} `json:"data"`
}

// getAutoDiscoveryFilePath 获取自动发现配置文件路径
func getAutoDiscoveryFilePath() string {
	// 获取程序运行目录
	execPath, err := os.Executable()
	if err != nil {
		log.Println("Failed to get executable path:", err)
		return "auto-discovery.json"
	}
	execDir := filepath.Dir(execPath)
	return filepath.Join(execDir, "auto-discovery.json")
}

// loadAutoDiscoveryConfig 加载自动发现配置
func loadAutoDiscoveryConfig() (*AutoDiscoveryConfig, error) {
	configPath := getAutoDiscoveryFilePath()

	// 检查文件是否存在
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return nil, nil // 文件不存在，返回nil
	}

	// 读取文件内容（历史版本是 0644，读到后顺手收紧）
	if err := securefile.Secure(configPath); err != nil {
		log.Printf("[security] could not restrict %s: %v", configPath, err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read auto-discovery config: %v", err)
	}

	// 解析JSON
	var config AutoDiscoveryConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse auto-discovery config: %v", err)
	}

	return &config, nil
}

// saveAutoDiscoveryConfig 保存自动发现配置
func saveAutoDiscoveryConfig(config *AutoDiscoveryConfig) error {
	configPath := getAutoDiscoveryFilePath()

	// 序列化为JSON
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal auto-discovery config: %v", err)
	}

	// 写入文件：里面是 uuid + token，等价于节点凭据，只允许服务账户读取
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write auto-discovery config: %v", err)
	}
	if err := securefile.Secure(configPath); err != nil {
		log.Printf("[security] could not restrict %s: %v", configPath, err)
	}

	log.Printf("Auto-discovery config saved to: %s", configPath)
	return nil
}

// registerWithAutoDiscovery 使用自动发现key注册
func registerWithAutoDiscovery() error {
	// 构造注册请求
	requestData := RegisterRequest{
		Key: flags.AutoDiscoveryKey,
	}

	hostname, _ := os.Hostname()

	jsonData, err := json.Marshal(requestData)
	if err != nil {
		return fmt.Errorf("failed to marshal register request: %v", err)
	}

	client := dnsresolver.GetHTTPClientWithPreference(30*time.Second, flags.PreferIPVersion)
	pool := endpointpool.Default()
	tried := make(map[string]bool)
	var lastErr error
	for {
		base, ok := pool.PickExcluding(tried)
		if !ok {
			break
		}
		tried[base] = true
		endpoint, convErr := utils.ConvertIDNToASCII(strings.TrimSuffix(base, "/"))
		if convErr != nil {
			log.Printf("Warning: Failed to convert IDN to ASCII for %s: %v", base, convErr)
			endpoint = strings.TrimSuffix(base, "/")
		}
		registerURL := fmt.Sprintf("%s/api/clients/register?name=%s", endpoint, url.QueryEscape(hostname))

		req, reqErr := http.NewRequest("POST", registerURL, bytes.NewBuffer(jsonData))
		if reqErr != nil {
			lastErr = fmt.Errorf("failed to create register request: %w", reqErr)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", flags.AutoDiscoveryKey))

		started := time.Now()
		resp, doErr := client.Do(req)
		if doErr != nil {
			pool.MarkFailure(base, doErr)
			lastErr = fmt.Errorf("failed to send register request to %s: %s", base, endpointpool.SanitizeError(doErr))
			continue
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			pool.MarkFailure(base, readErr)
			lastErr = fmt.Errorf("failed to read register response from %s: %w", base, readErr)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			err := fmt.Errorf("register request failed with status %d: %s", resp.StatusCode, endpointpool.SanitizeText(string(respBody)))
			if resp.StatusCode >= 500 {
				pool.MarkFailure(base, err)
				lastErr = err
				continue
			}
			return err
		}
		var registerResp RegisterResponse
		if err := json.Unmarshal(respBody, &registerResp); err != nil {
			pool.MarkFailure(base, err)
			lastErr = fmt.Errorf("failed to parse register response from %s: %w", base, err)
			continue
		}
		if registerResp.Status != "success" {
			return fmt.Errorf("register request failed: %s", registerResp.Message)
		}
		pool.MarkSuccess(base, time.Since(started))

		config := &AutoDiscoveryConfig{
			UUID:  registerResp.Data.UUID,
			Token: registerResp.Data.Token,
		}
		if err := saveAutoDiscoveryConfig(config); err != nil {
			return fmt.Errorf("failed to save auto-discovery config: %v", err)
		}
		flags.Token = registerResp.Data.Token
		log.Printf("Successfully registered with auto-discovery via %s. UUID: %s", base, registerResp.Data.UUID)
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no endpoints available")
	}
	return lastErr
}

// handleAutoDiscovery 处理自动发现逻辑
func handleAutoDiscovery() error {
	// 尝试加载现有配置
	config, err := loadAutoDiscoveryConfig()
	if err != nil {
		log.Printf("Failed to load auto-discovery config: %v", err)
		// 继续尝试注册
	}

	if config != nil {
		// 配置文件存在，使用现有token
		flags.Token = config.Token
		log.Printf("Using existing auto-discovery token for UUID: %s", config.UUID)
		return nil
	}

	// 配置文件不存在，进行注册
	log.Println("Auto-discovery config not found, registering with server...")
	return registerWithAutoDiscovery()
}
