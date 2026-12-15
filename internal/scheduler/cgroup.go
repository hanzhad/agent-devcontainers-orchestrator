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
