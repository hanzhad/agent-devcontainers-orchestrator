package cache

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	// ProtectionWindow prevents deleting any cache file accessed or modified within the last hour.
	ProtectionWindow = time.Hour
)

type cacheFileEntry struct {
	path     string
	size     int64
	lastUsed time.Time
}

// PruneDirectory deletes the oldest files in dir ranked by max(atime, mtime) until
// total remaining bytes are <= limitBytes, strictly skipping any file whose
// max(atime, mtime) is newer than 1 hour relative to now.
func PruneDirectory(dir string, limitBytes int64, now time.Time) (int64, error) {
	reclaimed, _, err := PruneDirectoryStats(dir, limitBytes, now)
	return reclaimed, err
}

// PruneDirectoryStats performs LRU pruning on dir like PruneDirectory and returns
// both reclaimedBytes and remainingBytes.
func PruneDirectoryStats(dir string, limitBytes int64, now time.Time) (reclaimedBytes int64, remainingBytes int64, err error) {
	if limitBytes < 0 {
		limitBytes = 0
	}
	if now.IsZero() {
		now = time.Now()
	}

	var entries []cacheFileEntry
	var totalBytes int64

	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			if os.IsNotExist(infoErr) {
				return nil
			}
			return infoErr
		}
		size := info.Size()
		totalBytes += size
		entries = append(entries, cacheFileEntry{
			path:     path,
			size:     size,
			lastUsed: fileLastUsed(info),
		})
		return nil
	})
	if err != nil {
		return 0, 0, err
	}

	if totalBytes <= limitBytes {
		return 0, totalBytes, nil
	}

	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].lastUsed.Equal(entries[j].lastUsed) {
			return entries[i].lastUsed.Before(entries[j].lastUsed)
		}
		return entries[i].path < entries[j].path
	})

	cutoff := now.Add(-ProtectionWindow)
	var reclaimed int64
	for _, entry := range entries {
		if totalBytes <= limitBytes {
			break
		}
		// Never delete files touched within the current hour (< 3600s).
		if !entry.lastUsed.Before(cutoff) {
			continue
		}
		if rmErr := os.Remove(entry.path); rmErr != nil {
			if os.IsNotExist(rmErr) {
				continue
			}
			return reclaimed, totalBytes, rmErr
		}
		totalBytes -= entry.size
		reclaimed += entry.size
	}

	return reclaimed, totalBytes, nil
}
