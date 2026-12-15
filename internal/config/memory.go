package config

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// DefaultSlotMemoryBytes defaults slot peak memory to 2 GiB when hostRequirements.memory is unset.
	DefaultSlotMemoryBytes int64 = 2 * 1024 * 1024 * 1024
)

// ParseMemoryBytes parses a Dev Containers memory string (e.g. "4gb", "512MiB", "2g") into bytes.
func ParseMemoryBytes(spec string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(spec))
	if s == "" {
		return DefaultSlotMemoryBytes, nil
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