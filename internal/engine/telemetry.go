package engine

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type NodeTelemetry struct {
	Node               string            `json:"node"`
	SampledAt          int64             `json:"sampled_at"`
	CPUModel           string            `json:"cpu_model,omitempty"`
	CPUCores           int               `json:"cpu_cores,omitempty"`
	OSVersion          string            `json:"os_version,omitempty"`
	CPUPercent         *float64          `json:"cpu_percent,omitempty"`
	LoadAvg            string            `json:"load_avg,omitempty"`
	MemUsedMB          int64             `json:"mem_used_mb"`
	MemoryPressureFree *float64          `json:"memory_pressure_free,omitempty"`
	MemTotalMB         int64             `json:"mem_total_mb"`
	MemPercent         *float64          `json:"mem_percent,omitempty"`
	GPUPercent         *float64          `json:"gpu_percent,omitempty"`
	GPUCores           int               `json:"gpu_cores,omitempty"`
	NPUCores           int               `json:"npu_cores,omitempty"`
	Process            *ProcessTelemetry `json:"process,omitempty"`
	GPUModel           string            `json:"gpu_model,omitempty"`
	VRAMUsedMB         *int64            `json:"vram_used_mb,omitempty"`
	VRAMTotalMB        int64             `json:"vram_total_mb,omitempty"`
	VRAMUnified        bool              `json:"vram_unified,omitempty"`
	DiskUsedGB         float64           `json:"disk_used_gb"`
	DiskTotalGB        float64           `json:"disk_total_gb"`
	DiskPercent        *float64          `json:"disk_percent,omitempty"`
	NetRxBps           *int64            `json:"net_rx_bps,omitempty"`
	NetTxBps           *int64            `json:"net_tx_bps,omitempty"`
	Error              string            `json:"error,omitempty"`
}

var telemetryProbeScript = `
OS=$(uname -s)
echo "OS=$OS"
if [ "$OS" = "Darwin" ]; then
  echo "OS_VER=macOS $(sw_vers -productVersion 2>/dev/null)"
  echo "CPU_MODEL=$(sysctl -n machdep.cpu.brand_string 2>/dev/null)"
  echo "CPU_CORES=$(sysctl -n hw.ncpu 2>/dev/null)"
  echo "LOAD=$(sysctl -n vm.loadavg 2>/dev/null | tr -d '{}' | awk '{print $1}')"
  net_bytes() { netstat -ibn 2>/dev/null | awk '$3 ~ /^<Link#/ && $1 ~ /^en[0-9]+$/ && NF>=10 { rx += $(NF-4); tx += $(NF-1) } END { printf "%.0f %.0f\n", rx, tx }'; }
  n1=$(net_bytes)
  LC_ALL=C top -l 2 -s 1 -n 0 2>/dev/null | awk '/^CPU usage:/ {if (++n==2) {gsub(/%/,"",$7); if ($7 ~ /^[0-9.]+$/ && ($7+0)>=0 && ($7+0)<=100) printf "CPU_PCT=%.1f\n",100-($7+0)}}'
  n2=$(net_bytes)
  printf '%s\n%s\n' "$n1" "$n2" | awk 'NR==1&&NF==2 {r=$1;t=$2;ok=1} NR==2&&NF==2&&ok {dr=$1-r;dt=$2-t;if(dr>=0&&dt>=0) printf "NET_BPS=%.0f %.0f\n", dr, dt}'
  echo "MEM_BYTES=$(sysctl -n hw.memsize 2>/dev/null)"
  vm_stat 2>/dev/null | awk '/page size of/ { for(i=1;i<=NF;i++) if ($i ~ /^[0-9]+$/) { ps=$i; break } } /^Anonymous pages:/ { gsub(/\./,"",$NF); anon=$NF } /^Pages active:/ { gsub(/\./,"",$NF); act=$NF } /^Pages purgeable:/ { gsub(/\./,"",$NF); purg=$NF } /^Pages wired down:/ { gsub(/\./,"",$NF); wired=$NF } /^Pages occupied by compressor:/ { gsub(/\./,"",$NF); comp=$NF } END { if (ps>0) { app=(anon>0 ? anon-purg : act); if (app<0) app=0; used=app+wired+comp; if (used>0) printf "MEM_USED_BYTES=%.0f\n", used*ps } }'
  echo "MEM_FREE_PCT=$(memory_pressure -Q 2>/dev/null | awk '/free percentage/ {gsub(/%/,"",$NF); print $NF}')"
  echo "UNIFIED=$(uname -m)"
  echo "VRAM_LIMIT_MB=$(sysctl -n iogpu.wired_limit_mb 2>/dev/null || echo 0)"
  if [ "${MAGTERM_NATIVE_REGISTRY:-}" != "1" ]; then
  # Select numeric properties only. Raw registry data never leaves this pipeline.
  ioreg -r -c IOAccelerator -d 1 -l -w 0 2>/dev/null | awk '
    /"PerformanceStatistics"/ { if (match($0, /"Device Utilization %"=[0-9]+/)) { v=substr($0,RSTART,RLENGTH);sub(/.*=/,"",v);print "GPU_PCT=" v; exit } }'
  ioreg -r -c IOAccelerator -d 1 -l -w 0 2>/dev/null | awk '/"gpu-core-count" = [0-9]+/ {print "GPU_CORES=" $NF;exit}'
  ioreg -r -c H11ANEIn -d 1 -l -w 0 2>/dev/null | awk '/"DeviceProperties"/ {if (match($0, /"ANEDevicePropertyNumANECores"=[0-9]+/)) {v=substr($0,RSTART,RLENGTH);sub(/.*=/,"",v);print "NPU_CORES=" v;exit}}'

  fi
  df -k / 2>/dev/null | awk 'NR==2 {print "DISK_KB=" $2 " " $3 " " $5}'
else
  OSV=$(awk -F= '/^PRETTY_NAME=/ {gsub(/"/,"",$2); print $2; exit}' /etc/os-release 2>/dev/null)
  echo "OS_VER=${OSV:-Linux}"
  CPUM=$(awk -F: '/^(model name|Hardware|system type|cpu model)/ {sub(/^[ \t]+/,"",$2); print $2; exit}' /proc/cpuinfo 2>/dev/null)
  if [ -z "$CPUM" ]; then CPUM="Linux $(uname -m 2>/dev/null)"; fi
  echo "CPU_MODEL=${CPUM}"
  CORES=$(nproc 2>/dev/null || grep -c ^processor /proc/cpuinfo 2>/dev/null || echo 1)
  echo "CPU_CORES=${CORES:-1}"
  echo "LOAD=$(awk '{print $1}' /proc/loadavg 2>/dev/null)"
  net_bytes() { [ -r /proc/net/dev ] && awk 'NR>2 { sub(/:/," "); if ($1 != "lo" && $1 !~ /^(veth|docker)/) { rx += $2; tx += $10 } } END { printf "%.0f %.0f\n", rx, tx }' /proc/net/dev; }
  if [ -r /proc/stat ]; then
    cpu_ticks() { awk '/^cpu / {t=0; for(i=2;i<=9&&i<=NF;i++)t+=$i; print t,$5+$6; exit}' /proc/stat; }
    a=$(cpu_ticks); n1=$(net_bytes); sleep 1; b=$(cpu_ticks); n2=$(net_bytes)
    printf '%s\n%s\n' "$a" "$b" | awk 'NR==1&&NF==2 {t=$1;idle=$2;ok=1} NR==2&&NF==2&&ok {dt=$1-t;di=$2-idle;if(dt>0&&di>=0&&di<=dt) printf "CPU_PCT=%.1f\n",100*(dt-di)/dt}'
    printf '%s\n%s\n' "$n1" "$n2" | awk 'NR==1&&NF==2 {r=$1;t=$2;ok=1} NR==2&&NF==2&&ok {dr=$1-r;dt=$2-t;if(dr>=0&&dt>=0) printf "NET_BPS=%.0f %.0f\n", dr, dt}'
  fi
  awk '/^MemTotal:/ {t=$2} /^MemAvailable:/ {a=$2; ha=1} /^MemFree:/ {f=$2} /^Buffers:/ {b=$2} /^Cached:/ {c=$2} END {if (!ha) a=f+b+c; u=t-a; if (u<0) u=0; printf "MEM_KB=%d %d\n", t, u}' /proc/meminfo 2>/dev/null
  if command -v nvidia-smi >/dev/null 2>&1; then
    nvidia-smi --query-gpu=utilization.gpu --format=csv,noheader,nounits 2>/dev/null | head -n 1 | awk '/^[0-9]+$/ {print "GPU_PCT=" $1}'
    nvidia-smi --query-gpu=name,memory.used,memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1 | awk -F',' '{gsub(/^[ \t]+|[ \t]+$/,"",$1); gsub(/^[ \t]+|[ \t]+$/,"",$2); gsub(/^[ \t]+|[ \t]+$/,"",$3); print "GPU=" $1 "|" $2 "|" $3}'
  fi
  df -k / 2>/dev/null | awk 'NR==2 {print "DISK_KB=" $2 " " $3 " " $5}'
fi
`

func parseTelemetryOutput(node, out string) NodeTelemetry {
	t := NodeTelemetry{
		Node:      node,
		SampledAt: time.Now().UnixMilli(),
	}
	kv := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			kv[k] = strings.TrimSpace(v)
		}
	}
	t.OSVersion = kv["OS_VER"]
	t.CPUModel = kv["CPU_MODEL"]
	t.CPUCores, _ = strconv.Atoi(kv["CPU_CORES"])
	if t.CPUCores <= 0 && node == "local" {
		t.CPUCores = runtime.NumCPU()
	}
	t.LoadAvg = kv["LOAD"]
	if p, e := strconv.ParseFloat(kv["GPU_PCT"], 64); e == nil && p >= 0 && p <= 100 {
		t.GPUPercent = &p
	}
	if n, e := strconv.Atoi(kv["GPU_CORES"]); e == nil && n > 0 && n <= 1024 {
		t.GPUCores = n
	}
	if n, e := strconv.Atoi(kv["NPU_CORES"]); e == nil && n > 0 && n <= 1024 {
		t.NPUCores = n
	}
	// Only report a measured interval, never derive utilization from load.
	if pct, e := strconv.ParseFloat(kv["CPU_PCT"], 64); e == nil && pct >= 0 && pct <= 100 {
		t.CPUPercent = &pct
	}

	if kv["OS"] == "Darwin" {
		if memBytes, err := strconv.ParseInt(kv["MEM_BYTES"], 10, 64); err == nil && memBytes > 0 {
			t.MemTotalMB = memBytes / (1024 * 1024)
			if usedBytes, err := strconv.ParseInt(kv["MEM_USED_BYTES"], 10, 64); err == nil && usedBytes >= 0 && usedBytes <= memBytes {
				t.MemUsedMB = usedBytes / (1024 * 1024)
				pct := math.Round(float64(usedBytes)/float64(memBytes)*1000) / 10
				t.MemPercent = &pct
			}
			if freePct, err := strconv.ParseFloat(kv["MEM_FREE_PCT"], 64); err == nil && freePct >= 0 && freePct <= 100 {
				t.MemoryPressureFree = &freePct
			}
			if kv["UNIFIED"] == "arm64" {
				t.VRAMUnified = true
				if lim, err := strconv.ParseInt(kv["VRAM_LIMIT_MB"], 10, 64); err == nil && lim > 0 {
					t.VRAMTotalMB = lim
				}
			}
		}
	} else {
		if parts := strings.Fields(kv["MEM_KB"]); len(parts) == 2 {
			totKB, e1 := strconv.ParseInt(parts[0], 10, 64)
			usedKB, e2 := strconv.ParseInt(parts[1], 10, 64)
			if e1 == nil && e2 == nil && totKB > 0 && usedKB >= 0 && usedKB <= totKB {
				t.MemTotalMB = totKB / 1024
				t.MemUsedMB = usedKB / 1024
				pct := math.Round(float64(usedKB)/float64(totKB)*1000) / 10
				t.MemPercent = &pct
			}
		}
		if g := kv["GPU"]; g != "" {
			parts := strings.Split(g, "|")
			if len(parts) == 3 {
				t.GPUModel = strings.TrimSpace(parts[0])
				used, e1 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
				total, e2 := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
				if e1 == nil && e2 == nil && total > 0 && used >= 0 && used <= total {
					t.VRAMUsedMB = &used
					t.VRAMTotalMB = total
				}
			}
		}
	}

	if parts := strings.Fields(kv["DISK_KB"]); len(parts) >= 2 {
		totKB, e1 := strconv.ParseFloat(parts[0], 64)
		usedKB, e2 := strconv.ParseFloat(parts[1], 64)
		if e1 == nil && e2 == nil && totKB > 0 && usedKB >= 0 && usedKB <= totKB && !math.IsInf(totKB, 0) {
			t.DiskTotalGB = math.Round((totKB/(1024*1024))*10) / 10
			t.DiskUsedGB = math.Round((usedKB/(1024*1024))*10) / 10
			if len(parts) >= 3 {
				if p, err := strconv.ParseFloat(strings.TrimSuffix(parts[2], "%"), 64); err == nil {
					if p >= 0 && p <= 100 {
						t.DiskPercent = &p
					}
				}
			}
			if t.DiskPercent == nil {
				pct := math.Round((usedKB/totKB)*1000) / 10
				t.DiskPercent = &pct
			}
		}
	}
	if parts := strings.Fields(kv["NET_BPS"]); len(parts) == 2 {
		rx, e1 := strconv.ParseInt(parts[0], 10, 64)
		tx, e2 := strconv.ParseInt(parts[1], 10, 64)
		if e1 == nil && e2 == nil && rx >= 0 && tx >= 0 {
			t.NetRxBps = &rx
			t.NetTxBps = &tx
		}
	}
	return t
}

func (s *Store) sampleNodeTelemetry(ctx context.Context, node string, selected Node) NodeTelemetry {
	node = strings.TrimSpace(node)
	if node == "" {
		node = "local"
	}
	pctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	if node == "local" {
		if winTel, ok := sampleLocalPlatformTelemetry(pctx); ok {
			return winTel
		}
	}
	var out []byte
	var err error
	var before processSnapshot
	if node == "local" {
		before = sampleProcess(pctx)
		cmd := exec.CommandContext(pctx, "/bin/sh", "-c", telemetryProbeScript)
		if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
			cmd.Env = append(os.Environ(), "MAGTERM_NATIVE_REGISTRY=1")
		}
		out, err = cmd.Output()
	} else {
		n := selected
		if !n.IsNativeSSH() {
			return NodeTelemetry{Node: node, SampledAt: time.Now().UnixMilli(), Error: "暂不支持此接入模式的遥测"}
		}
		sshBin, lErr := executable("ssh")
		if lErr != nil {
			return NodeTelemetry{Node: node, SampledAt: time.Now().UnixMilli(), Error: "未找到 ssh 客户端"}
		}
		_, _, rt, _, _ := s.Mux.Snapshot(n.Name)
		if rt == nil {
			_, rt, _, _, _ = s.Mux.EnsureReady(pctx, n)
		}
		args := append([]string{"-T", "-n"}, s.Mux.MuxArgs(n, true)...)
		if rt != nil && rt.OS == "windows" {
			psProbe := `[Console]::OutputEncoding=[Text.Encoding]::UTF8; $os=Get-CimInstance Win32_OperatingSystem; $cpu=Get-CimInstance Win32_Processor | Select-Object -First 1; $d=Get-PSDrive -Name ($env:SystemDrive.TrimEnd(':')) -ErrorAction SilentlyContinue; Write-Output "OS=Windows"; Write-Output "OS_VER=$($os.Caption) ($($os.Version))"; Write-Output "CPU_MODEL=$($cpu.Name)"; Write-Output "CPU_CORES=$([Environment]::ProcessorCount)"; if ($cpu.LoadPercentage -ne $null) { Write-Output "CPU_PCT=$($cpu.LoadPercentage)" }; $tot=[int64]$os.TotalVisibleMemorySize; $used=$tot-[int64]$os.FreePhysicalMemory; Write-Output "MEM_KB=$tot $used"; if ($d) { $dt=[int64](($d.Used+$d.Free)/1024); $du=[int64]($d.Used/1024); Write-Output "DISK_KB=$dt $du" }`
			args = append(args, n.SSHTarget, "powershell -NoLogo -NoProfile -NonInteractive -EncodedCommand "+encodePowerShellCommand(psProbe))
		} else {
			args = append(args, n.SSHTarget, "sh -c "+shellQuote(telemetryProbeScript))
		}
		cmd := exec.CommandContext(pctx, sshBin, args...)
		setDetachedSysProcAttr(cmd)
		cmd.Env = cleanEnv()
		out, err = cmd.Output()
	}
	if err != nil {
		return NodeTelemetry{
			Node:      node,
			SampledAt: time.Now().UnixMilli(),
			Error:     fmt.Sprintf("遥测采样失败: %v", err),
		}
	}
	t := parseTelemetryOutput(node, string(out))
	if node == "local" {
		t.Process = processDelta(before, sampleProcess(pctx))
		nativeHostRegistry(&t)
	}
	return t
}

// Share on-demand samples by exact device configuration. No background timer.
func (s *Store) SampleNodeTelemetry(ctx context.Context, node string) NodeTelemetry {
	node = strings.TrimSpace(node)
	if node == "" {
		node = "local"
	}
	unknown := func(message string) NodeTelemetry {
		return NodeTelemetry{Node: node, SampledAt: time.Now().UnixMilli(), Error: message}
	}
	var n Node
	if node != "local" {
		var e error
		n, e = s.Node(node)
		if e != nil {
			return unknown("节点不存在")
		}
	}
	t, e := s.telemetryObservations.getWithTimeout(ctx, node, n, false, 7*time.Second, func(work context.Context) (NodeTelemetry, time.Duration, error) {
		select {
		case s.observationSlots <- struct{}{}:
			defer func() { <-s.observationSlots }()
		case <-work.Done():
			return NodeTelemetry{}, 0, work.Err()
		}
		t := s.sampleNodeTelemetry(work, node, n)
		ttl := 4 * time.Second
		if t.Error != "" {
			ttl = time.Second
		}
		return t, ttl, nil
	})
	if e != nil {
		return unknown(e.Error())
	}
	if node != "local" {
		current, e := s.Node(node)
		if e != nil || !reflect.DeepEqual(n, current) {
			return unknown("设备已变更")
		}
	}
	return t
}

func (s *Store) SampleAllTelemetry(ctx context.Context, p Principal) map[string]NodeTelemetry {
	names := []string{}
	if p.AllowsNode("local") {
		names = append(names, "local")
	}
	if nodes, err := s.Nodes(); err == nil {
		for _, n := range nodes {
			if p.AllowsNode(n.Name) && n.IsNativeSSH() {
				names = append(names, n.Name)
			}
		}
	}
	res := make(map[string]NodeTelemetry, len(names))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, name := range names {
		wg.Add(1)
		go func(nodeName string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			t := s.SampleNodeTelemetry(ctx, nodeName)
			mu.Lock()
			res[nodeName] = t
			mu.Unlock()
		}(name)
	}
	wg.Wait()
	return res
}
