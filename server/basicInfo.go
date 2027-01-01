package server

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
	monitoring "github.com/komari-monitor/komari-agent/monitoring/unit"
	"github.com/komari-monitor/komari-agent/protocol/transport"
	v2 "github.com/komari-monitor/komari-agent/protocol/v2"
	"github.com/komari-monitor/komari-agent/update"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig

const basicInfoAttemptTimeout = 5 * time.Second

func DoUploadBasicInfoWorks() {
	ticker := time.NewTicker(time.Duration(minPositiveInterval(flags.InfoReportInterval)) * time.Minute)
	for range ticker.C {
		err := uploadBasicInfo()
		if err != nil {
			log.Println("Error uploading basic info:", err)
		}
	}
}
func UpdateBasicInfo() {
	err := uploadBasicInfo()
	if err != nil {
		log.Println("Error uploading basic info:", err)
	} else {
		log.Println("Basic info uploaded successfully")
	}
}
func uploadBasicInfo() error {
	cpu := monitoring.CpuStaticInfo()

	osname := monitoring.OSName()
	kernelVersion := monitoring.KernelVersion()
	ipv4, ipv6, _ := monitoring.GetIPAddress()

	data := map[string]interface{}{
		"cpu_name":           cpu.CPUName,
		"cpu_cores":          cpu.CPUCores,
		"cpu_physical_cores": cpu.CPUPhysicalCores,
		"arch":               cpu.CPUArchitecture,
		"os":                 osname,
		"kernel_version":     kernelVersion,
		"ipv4":               ipv4,
		"ipv6":               ipv6,
		"mem_total":          monitoring.Ram().Total,
		"swap_total":         monitoring.Swap().Total,
		"disk_total":         monitoring.Disk().Total,
		"gpu_name":           monitoring.GpuName(),
		"virtualization":     monitoring.Virtualized(),
		"version":            update.CurrentVersion,
	}

	return tryUploadData(data)
}

func tryUploadData(data map[string]interface{}) error {
	return tryUploadDataWithProtocol(data)
}

func tryUploadDataWithProtocol(data map[string]interface{}) error {
	payload := v2.BuildBasicInfoPayload(data)
	body := payload
	compressed := false
	if !flags.DisableCompression {
		if gz, err := transport.GzipBytes(payload); err == nil {
			body = gz
			compressed = true
		}
	}

	client := dnsresolver.GetHTTPClientWithPreference(basicInfoAttemptTimeout, flags.PreferIPVersion)
	pool := endpointpool.Default()
	tried := make(map[string]bool)
	var lastErr error
	for {
		base, ok := pool.PickExcluding(tried)
		if !ok {
			break
		}
		tried[base] = true
		endpoint := base + "/api/clients/v2/rpc?token=" + flags.Token
		req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if compressed {
			req.Header.Set("Content-Encoding", "gzip")
		}
		started := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			pool.MarkFailure(base, err)
			lastErr = errors.New(endpointpool.SanitizeError(err))
			continue
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			pool.MarkFailure(base, readErr)
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			err := &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(respBody)}
			// Any non-200 status (4xx WAF/auth/misroute as well as 5xx) marks
			// this endpoint unhealthy and fails over to the next one.
			pool.MarkFailure(base, err)
			lastErr = err
			continue
		}
		if len(bytes.TrimSpace(respBody)) > 0 {
			if _, err := parseV2Response(respBody); err != nil {
				pool.MarkFailure(base, err)
				lastErr = err
				continue
			}
		}
		pool.MarkSuccess(base, time.Since(started))
		return nil
	}
	if lastErr == nil {
		lastErr = &httpStatusError{StatusCode: 0, Status: "no endpoints available"}
	}
	return lastErr
}
