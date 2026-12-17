package scheduler

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MemReader reads live pool memory usage in bytes.
type MemReader interface {
	ReadPoolUsedBytes(ctx context.Context) (int64, error)
}

type cgroupMemReader struct {
	cgroupRoot string
}

func (r *cgroupMemReader) ReadPoolUsedBytes(_ context.Context) (int64, error) {
	if r.cgroupRoot != "" {
		used, ok, err := ReadCgroupMemoryUsed(r.cgroupRoot)
		if err != nil {
			return 0, err
		}
		if ok {
			return used, nil
		}
	}
	return 0, nil
}

// ReadCgroupMemoryUsed reads Linux cgroups v2 memory.current - inactive_file
// from cgroupDir. It returns ok=false when the cgroup files do not exist.
func ReadCgroupMemoryUsed(cgroupDir string) (used int64, ok bool, err error) {
	currBytes, err := os.ReadFile(filepath.Join(cgroupDir, "memory.current"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	current, err := strconv.ParseInt(strings.TrimSpace(string(currBytes)), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("parse memory.current: %w", err)
	}

	var inactiveFile int64
	statBytes, err := os.ReadFile(filepath.Join(cgroupDir, "memory.stat"))
	if err == nil {
		inactiveFile = parseMemoryStatInactiveFile(string(statBytes))
	} else if !os.IsNotExist(err) {
		return 0, false, err
	}

	used = current - inactiveFile
	if used < 0 {
		used = 0
	}
	return used, true, nil
}

func parseMemoryStatInactiveFile(statContent string) int64 {
	scanner := bufio.NewScanner(strings.NewReader(statContent))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == "inactive_file" {
			v, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil && v > 0 {
				return v
			}
			return 0
		}
	}
	return 0
}

// ReadCgroupMemoryPeak reads Linux cgroups v2 memory.peak in bytes from cgroupDir.
// It returns ok=false when the cgroup file does not exist.
func ReadCgroupMemoryPeak(cgroupDir string) (peak int64, ok bool, err error) {
	if strings.TrimSpace(cgroupDir) == "" {
		return 0, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(cgroupDir, "memory.peak"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("parse memory.peak: %w", err)
	}
	if v < 0 {
		v = 0
	}
	return v, true, nil
}

// ReadCgroupOOMKills reads the oom_kill counter from Linux cgroups v2 memory.events.
// It returns ok=false when memory.events does not exist.
func ReadCgroupOOMKills(cgroupDir string) (kills int64, ok bool, err error) {
	if strings.TrimSpace(cgroupDir) == "" {
		return 0, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(cgroupDir, "memory.events"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == "oom_kill" {
			v, pErr := strconv.ParseInt(fields[1], 10, 64)
			if pErr != nil {
				return 0, false, fmt.Errorf("parse memory.events oom_kill: %w", pErr)
			}
			return v, true, nil
		}
	}
	return 0, true, nil
}

// ResolveContainerCgroupDir returns the first existing Linux cgroups v2 directory
// for a slot container, checking an explicit cgroupPath first and then common
// Docker cgroupfs and systemd layouts under cgroupRoot and /sys/fs/cgroup.
func ResolveContainerCgroupDir(cgroupRoot, cgroupPath, containerID string) string {
	var candidates []string
	if cp := strings.TrimSpace(cgroupPath); cp != "" {
		if filepath.IsAbs(cp) {
			candidates = append(candidates, cp)
		}
		candidates = append(candidates, filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(cp, "/")))
	}
	if cid := strings.TrimSpace(containerID); cid != "" {
		root := strings.TrimSpace(cgroupRoot)
		if root == "" {
			root = DefaultCgroupRoot
		}
		candidates = append(candidates,
			filepath.Join(root, cid),
			filepath.Join(root, "docker-"+cid+".scope"),
			filepath.Join("/sys/fs/cgroup/docker", cid),
			filepath.Join("/sys/fs/cgroup/system.slice", "docker-"+cid+".scope"),
		)
	}
	for _, dir := range candidates {
		if _, err := os.Stat(filepath.Join(dir, "memory.current")); err == nil {
			return dir
		}
		if _, err := os.Stat(filepath.Join(dir, "memory.peak")); err == nil {
			return dir
		}
		if _, err := os.Stat(filepath.Join(dir, "memory.events")); err == nil {
			return dir
		}
	}
	return ""
}

// ProcMeminfo holds parsed byte values from /proc/meminfo.
type ProcMeminfo struct {
	MemTotalBytes     int64
	MemAvailableBytes int64
	MemFreeBytes      int64
	BuffersBytes      int64
	CachedBytes       int64
}

// UsedBytes returns estimated active memory usage from /proc/meminfo.
func (p ProcMeminfo) UsedBytes() int64 {
	if p.MemTotalBytes <= 0 {
		return 0
	}
	avail := p.MemAvailableBytes
	if avail <= 0 {
		avail = p.MemFreeBytes + p.BuffersBytes + p.CachedBytes
	}
	used := p.MemTotalBytes - avail
	if used < 0 {
		return 0
	}
	return used
}

// ParseProcMeminfo parses /proc/meminfo format into byte counts.
func ParseProcMeminfo(r io.Reader) (ProcMeminfo, error) {
	var info ProcMeminfo
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if len(fields) == 0 {
			continue
		}
		val, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		mult := int64(1)
		if len(fields) > 1 && strings.EqualFold(fields[1], "kB") {
			mult = 1024
		}
		bytesVal := val * mult
		switch key {
		case "MemTotal":
			info.MemTotalBytes = bytesVal
		case "MemAvailable":
			info.MemAvailableBytes = bytesVal
		case "MemFree":
			info.MemFreeBytes = bytesVal
		case "Buffers":
			info.BuffersBytes = bytesVal
		case "Cached":
			info.CachedBytes = bytesVal
		}
	}
	if err := scanner.Err(); err != nil {
		return ProcMeminfo{}, err
	}
	return info, nil
}

// ReadProcMeminfo reads and parses a /proc/meminfo file.
func ReadProcMeminfo(path string) (ProcMeminfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return ProcMeminfo{}, err
	}
	defer f.Close()
	return ParseProcMeminfo(f)
}

func detectDefaultPoolLimitBytes(cgroupRoot string) int64 {
	if envVal := strings.TrimSpace(os.Getenv("POOL_RAM_LIMIT")); envVal != "" {
		if parsed, err := parseMemorySpec(envVal); err == nil && parsed > 0 {
			return parsed
		}
	}

	candidates := []string{"/sys/fs/cgroup/memory.max"}
	if cgroupRoot != "" {
		candidates = append([]string{filepath.Join(cgroupRoot, "memory.max")}, candidates...)
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(raw))
		if s == "" || s == "max" {
			continue
		}
		if maxBytes, err := strconv.ParseInt(s, 10, 64); err == nil && maxBytes > 0 {
			return int64(float64(maxBytes) * DefaultPoolRatio)
		}
	}

	if info, err := ReadProcMeminfo("/proc/meminfo"); err == nil && info.MemTotalBytes > 0 {
		return int64(float64(info.MemTotalBytes) * DefaultPoolRatio)
	}

	return 4 * 1024 * 1024 * 1024
}

func parseMemorySpec(spec string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(spec))
	if s == "" {
		return 0, fmt.Errorf("empty memory value")
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"tib", 1024 * 1024 * 1024 * 1024},
		{"tb", 1024 * 1024 * 1024 * 1024},
		{"t", 1024 * 1024 * 1024 * 1024},
		{"gib", 1024 * 1024 * 1024},
		{"gb", 1024 * 1024 * 1024},
		{"g", 1024 * 1024 * 1024},
		{"mib", 1024 * 1024},
		{"mb", 1024 * 1024},
		{"m", 1024 * 1024},
		{"kib", 1024},
		{"kb", 1024},
		{"k", 1024},
		{"b", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil || val <= 0 {
				return 0, fmt.Errorf("invalid memory quantity %q", spec)
			}
			return int64(val * float64(u.mult)), nil
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val <= 0 {
		return 0, fmt.Errorf("invalid memory quantity %q", spec)
	}
	return val, nil
}

func enableSubtreeControllers(dir string, controllers []string) error {
	subtreePath := filepath.Join(dir, "cgroup.subtree_control")
	raw, err := os.ReadFile(subtreePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	enabled := make(map[string]bool)
	for _, tok := range strings.Fields(string(raw)) {
		enabled[tok] = true
	}
	for _, ctrl := range controllers {
		if enabled[ctrl] {
			continue
		}
		if err := os.WriteFile(subtreePath, []byte("+"+ctrl), 0o644); err != nil {
			return fmt.Errorf("enable +%s in %s: %w", ctrl, subtreePath, err)
		}
		enabled[ctrl] = true
	}
	return nil
}

func checkFileWritable(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func hasToken(content, target string) bool {
	for _, tok := range strings.Fields(content) {
		if tok == target {
			return true
		}
	}
	return false
}

// CheckCgroupV2 verifies cgroups v2 controller availability and pool cgroup writability.
func CheckCgroupV2(cgroupBase, poolCgroupDir string, requireCPU bool) (status, message, hint string) {
	if strings.TrimSpace(cgroupBase) == "" {
		cgroupBase = "/sys/fs/cgroup"
	}
	if strings.TrimSpace(poolCgroupDir) == "" {
		poolCgroupDir = DefaultCgroupRoot
	}

	raw, err := os.ReadFile(filepath.Join(cgroupBase, "cgroup.controllers"))
	if err != nil {
		return "warn",
			"cgroups v2 controllers file not readable",
			"Ensure Linux cgroup v2 is enabled and mount /sys/fs/cgroup:/sys/fs/cgroup:rw with cgroup: host."
	}
	if !hasToken(string(raw), "memory") {
		return "warn",
			"cgroups v2 memory controller not listed",
			"Enable memory cgroup controller in kernel boot args."
	}

	info, err := os.Stat(poolCgroupDir)
	if err != nil || !info.IsDir() {
		return "warn",
			fmt.Sprintf("pool cgroup directory %s does not exist (Layer 3 enforcement inactive)", poolCgroupDir),
			"Mount /sys/fs/cgroup:/sys/fs/cgroup:rw and set cgroup: host in deploy/docker-compose.yml."
	}

	highPath := filepath.Join(poolCgroupDir, "memory.high")
	if err := checkFileWritable(highPath); err != nil {
		if os.IsNotExist(err) {
			return "warn",
				fmt.Sprintf("pool cgroup %s is missing memory.high (memory controller not delegated)", poolCgroupDir),
				"Enable +memory in parent cgroup.subtree_control and mount /sys/fs/cgroup:/sys/fs/cgroup:rw with cgroup: host."
		}
		return "warn",
			fmt.Sprintf("pool cgroup memory.high at %s is not writable: %v", highPath, err),
			"Mount /sys/fs/cgroup:/sys/fs/cgroup:rw and set cgroup: host in deploy/docker-compose.yml."
	}

	if requireCPU {
		cpuMaxPath := filepath.Join(poolCgroupDir, "cpu.max")
		if err := checkFileWritable(cpuMaxPath); err != nil {
			if os.IsNotExist(err) {
				return "warn",
					fmt.Sprintf("pool cgroup %s is missing cpu.max while POOL_CPU_LIMIT is set", poolCgroupDir),
					"Enable +cpu in parent cgroup.subtree_control and mount /sys/fs/cgroup:/sys/fs/cgroup:rw with cgroup: host."
			}
			return "warn",
				fmt.Sprintf("pool cgroup cpu.max at %s is not writable: %v", cpuMaxPath, err),
				"Mount /sys/fs/cgroup:/sys/fs/cgroup:rw and set cgroup: host in deploy/docker-compose.yml."
		}
		return "ok", fmt.Sprintf("cgroups v2 memory and cpu controllers writable (%s)", poolCgroupDir), ""
	}

	return "ok", fmt.Sprintf("cgroups v2 memory controller writable (%s)", poolCgroupDir), ""
}
