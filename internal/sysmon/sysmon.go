package sysmon

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	profOnce    sync.Once
	profName    string
	profMaxFile int
	profConc    int

	cacheMu   sync.Mutex
	refreshMu sync.Mutex
	cachedAt  time.Time
	cachedVal Metrics

	staticDarwinOnce   sync.Once
	staticDiscreteOnce sync.Once
	staticTotalGB      float64
	staticGPUName      string
	staticUnified      bool
	staticHasNVSMI     bool
	staticHasROCM      bool
)

func runCmdTimeout(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

// Metrics holds live cross-platform hardware (macOS Apple Silicon, Linux/Windows CUDA/ROCm)
// and ionmux process telemetry.
type Metrics struct {
	TotalRAMGB    float64 `json:"total_ram_gb"`
	UsedRAMGB     float64 `json:"used_ram_gb"`
	RAMPercent    float64 `json:"ram_percent"`
	GPUName       string  `json:"gpu_name,omitempty"`
	TotalVRAMGB   float64 `json:"total_vram_gb,omitempty"`
	UsedVRAMGB    float64 `json:"used_vram_gb,omitempty"`
	VRAMPercent   float64 `json:"vram_percent,omitempty"`
	UnifiedMemory bool    `json:"unified_memory"`
	Profile       string  `json:"profile"` // compact | workstation | cluster
	MLXRAMGB      float64 `json:"mlx_ram_gb"`
	MLXRunning    bool    `json:"mlx_running"`
	IonmuxRAMMB   float64 `json:"ionmux_ram_mb"`
	Load1m        string  `json:"load_1m"`
}

// Collect samples OS memory, NVIDIA/AMD GPU VRAM (when present), local inference server status,
// load average, and ionmux RSS across macOS, Linux, and Windows.
func Collect() Metrics {
	var m Metrics

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m.IonmuxRAMMB = float64(ms.Sys) / (1024 * 1024)

	switch runtime.GOOS {
	case "darwin":
		collectDarwin(&m)
	case "linux":
		collectLinux(&m)
	case "windows":
		collectWindows(&m)
	}

	// Probe discrete NVIDIA CUDA or AMD ROCm GPUs on Linux/Windows rigs.
	if runtime.GOOS != "darwin" {
		collectDiscreteGPU(&m)
	}

	if m.TotalVRAMGB <= 0 {
		m.UnifiedMemory = true
	}
	if m.TotalVRAMGB > 0 && m.UsedVRAMGB > 0 {
		m.VRAMPercent = (m.UsedVRAMGB / m.TotalVRAMGB) * 100.0
	} else if m.UnifiedMemory {
		m.VRAMPercent = m.RAMPercent
	}

	m.Profile = classifyProfile(m.TotalRAMGB, m.TotalVRAMGB)
	return m
}

// CollectCached returns a cached Metrics snapshot if sampled within ttl,
// serializing refreshes so concurrent bursts never trigger a subprocess stampede.
func CollectCached(ttl time.Duration) Metrics {
	if ttl <= 0 {
		return Collect()
	}
	cacheMu.Lock()
	if !cachedAt.IsZero() && time.Since(cachedAt) < ttl {
		m := cachedVal
		cacheMu.Unlock()
		return m
	}
	cacheMu.Unlock()

	refreshMu.Lock()
	defer refreshMu.Unlock()

	cacheMu.Lock()
	if !cachedAt.IsZero() && time.Since(cachedAt) < ttl {
		m := cachedVal
		cacheMu.Unlock()
		return m
	}
	cacheMu.Unlock()

	fresh := Collect()
	cacheMu.Lock()
	cachedVal = fresh
	cachedAt = time.Now()
	cacheMu.Unlock()
	return fresh
}

// HardwareProfile returns (profile, maxFileBytes, batchConcurrency) cached once per process.
func HardwareProfile() (string, int, int) {
	profOnce.Do(func() {
		m := Collect()
		switch m.Profile {
		case "cluster":
			profName, profMaxFile, profConc = "cluster", 512*1024, 8
		case "workstation":
			profName, profMaxFile, profConc = "workstation", 192*1024, 4
		default:
			profName, profMaxFile, profConc = "compact", 32*1024, 1
		}
	})
	return profName, profMaxFile, profConc
}

func classifyProfile(totalRAMGB, totalVRAMGB float64) string {
	effective := totalVRAMGB
	if effective <= 0 {
		effective = totalRAMGB
	}
	switch {
	case effective >= 48:
		return "cluster"
	case effective >= 24:
		return "workstation"
	default:
		return "compact"
	}
}

func initStaticDarwin() {
	staticDarwinOnce.Do(func() {
		if out, err := runCmdTimeout(500*time.Millisecond, "sysctl", "-n", "hw.memsize"); err == nil {
			if totalBytes, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); err == nil && totalBytes > 0 {
				staticTotalGB = totalBytes / (1024 * 1024 * 1024)
			}
		}
		if out, err := runCmdTimeout(500*time.Millisecond, "sysctl", "-n", "machdep.cpu.brand_string"); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				if runtime.GOARCH == "arm64" {
					staticGPUName = s + " (Unified)"
					staticUnified = true
				} else {
					staticGPUName = s
				}
			}
		}
	})
}

func collectDarwin(m *Metrics) {
	initStaticDarwin()
	m.TotalRAMGB = staticTotalGB
	m.GPUName = staticGPUName
	if staticUnified {
		m.TotalVRAMGB = m.TotalRAMGB
		m.UnifiedMemory = true
	}

	if out, err := runCmdTimeout(750*time.Millisecond, "vm_stat"); err == nil {
		pageSize := 16384.0
		var active, wired, compressed float64
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "page size of") {
				for _, f := range strings.Fields(line) {
					if v, err := strconv.ParseFloat(f, 64); err == nil && v >= 4096 {
						pageSize = v
						break
					}
				}
			} else if strings.HasPrefix(line, "Pages active:") {
				active = parseVMStatVal(line)
			} else if strings.HasPrefix(line, "Pages wired down:") {
				wired = parseVMStatVal(line)
			} else if strings.HasPrefix(line, "Pages occupied by compressor:") {
				compressed = parseVMStatVal(line)
			}
		}
		usedBytes := (active + wired + compressed) * pageSize
		m.UsedRAMGB = usedBytes / (1024 * 1024 * 1024)
		if m.TotalRAMGB > 0 {
			m.RAMPercent = (m.UsedRAMGB / m.TotalRAMGB) * 100
		}
	}

	if out, err := runCmdTimeout(750*time.Millisecond, "pgrep", "-f", `[m]lx_lm\.server`); err == nil {
		pids := strings.Fields(strings.TrimSpace(string(out)))
		if len(pids) > 0 {
			m.MLXRunning = true
			var totalKB float64
			for _, pid := range pids {
				if rssOut, err := runCmdTimeout(500*time.Millisecond, "ps", "-o", "rss=", "-p", pid); err == nil {
					if kb, err := strconv.ParseFloat(strings.TrimSpace(string(rssOut)), 64); err == nil {
						totalKB += kb
					}
				}
			}
			m.MLXRAMGB = totalKB / (1024 * 1024)
		}
	}

	if out, err := runCmdTimeout(500*time.Millisecond, "sysctl", "-n", "vm.loadavg"); err == nil {
		fields := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}"))
		if len(fields) > 0 {
			m.Load1m = fields[0]
		}
	}

	if rssOut, err := runCmdTimeout(500*time.Millisecond, "ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())); err == nil {
		if kb, err := strconv.ParseFloat(strings.TrimSpace(string(rssOut)), 64); err == nil && kb > 0 {
			m.IonmuxRAMMB = kb / 1024.0
		}
	}
}

func collectLinux(m *Metrics) {
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var totalKB, availKB, freeKB, buffersKB, cachedKB float64
		var hasAvail bool
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				totalKB, _ = strconv.ParseFloat(fields[1], 64)
			case "MemAvailable:":
				availKB, _ = strconv.ParseFloat(fields[1], 64)
				hasAvail = true
			case "MemFree:":
				freeKB, _ = strconv.ParseFloat(fields[1], 64)
			case "Buffers:":
				buffersKB, _ = strconv.ParseFloat(fields[1], 64)
			case "Cached:":
				cachedKB, _ = strconv.ParseFloat(fields[1], 64)
			}
		}
		if !hasAvail {
			availKB = freeKB + buffersKB + cachedKB
		}
		if totalKB > 0 {
			usedKB := totalKB - availKB
			if usedKB < 0 {
				usedKB = 0
			}
			m.TotalRAMGB = totalKB / (1024 * 1024)
			m.UsedRAMGB = usedKB / (1024 * 1024)
			m.RAMPercent = (m.UsedRAMGB / m.TotalRAMGB) * 100
		}
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) > 0 {
			m.Load1m = fields[0]
		}
	}
}

func initStaticDiscreteTools() {
	staticDiscreteOnce.Do(func() {
		_, errNV := exec.LookPath("nvidia-smi")
		staticHasNVSMI = errNV == nil
		_, errROCM := exec.LookPath("rocm-smi")
		staticHasROCM = errROCM == nil
	})
}

func collectDiscreteGPU(m *Metrics) {
	initStaticDiscreteTools()
	// 1. NVIDIA CUDA via nvidia-smi (supports single and multi-GPU rigs by summing VRAM).
	if staticHasNVSMI {
		if out, err := runCmdTimeout(1500*time.Millisecond, "nvidia-smi", "--query-gpu=name,memory.total,memory.used", "--format=csv,noheader,nounits"); err == nil {
			var names []string
			var totMB, usedMB float64
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				parts := strings.Split(line, ",")
				if len(parts) < 3 {
					continue
				}
				names = append(names, strings.TrimSpace(parts[0]))
				t, _ := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
				u, _ := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
				totMB += t
				usedMB += u
			}
			if len(names) > 0 {
				allSame := true
				for _, nm := range names[1:] {
					if nm != names[0] {
						allSame = false
						break
					}
				}
				switch {
				case len(names) == 1:
					m.GPUName = names[0]
				case allSame:
					m.GPUName = strconv.Itoa(len(names)) + "x " + names[0]
				default:
					m.GPUName = strings.Join(names, " + ")
				}
				m.TotalVRAMGB = totMB / 1024.0
				m.UsedVRAMGB = usedMB / 1024.0
				return
			}
		}
	}

	// 2. AMD ROCm via rocm-smi fallback on Linux (bounded timeout).
	if staticHasROCM {
		if out, err := runCmdTimeout(1500*time.Millisecond, "rocm-smi", "--showmeminfo", "vram"); err == nil {
			var totB, usedB float64
			for _, line := range strings.Split(string(out), "\n") {
				low := strings.ToLower(line)
				fields := strings.Fields(line)
				if len(fields) == 0 {
					continue
				}
				val, _ := strconv.ParseFloat(fields[len(fields)-1], 64)
				if strings.Contains(low, "total memory") {
					totB += val
				} else if strings.Contains(low, "total used") {
					usedB += val
				}
			}
			if totB > 0 {
				m.GPUName = "AMD ROCm GPU"
				m.TotalVRAMGB = totB / (1024 * 1024 * 1024)
				m.UsedVRAMGB = usedB / (1024 * 1024 * 1024)
			}
		}
	}
}

func parseVMStatVal(line string) float64 {
	_, rhs, ok := strings.Cut(line, ":")
	if !ok {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimRight(strings.TrimSpace(rhs), "."), 64)
	return v
}
