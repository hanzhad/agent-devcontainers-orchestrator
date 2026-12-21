package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	// MaxDevcontainerFiles limits the number of files accepted in AcquireRequest.DevcontainerFiles.
	MaxDevcontainerFiles = 256
	// MaxDevcontainerTotalBytes limits the combined key+value payload size in AcquireRequest.DevcontainerFiles (1 MiB).
	MaxDevcontainerTotalBytes = 1 << 20
)

// IsForbiddenDevcontainerSecretPath reports whether relPath names profile.json, a path under secrets/,
// or a secret file (.env*, *.pem, *.key, *.token, *.pat, *.secret, id_rsa*, id_ed25519*, id_ecdsa*, container_signing*).
func IsForbiddenDevcontainerSecretPath(relPath string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	if norm == "" || norm == "." || norm == "/" {
		return false
	}
	cleaned := path.Clean(norm)
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.TrimRight(strings.ToLower(seg), ".") == "secrets" {
			return true
		}
	}
	base := strings.TrimRight(strings.ToLower(path.Base(cleaned)), ".")
	if base == "" || base == "." || base == "/" {
		return false
	}
	return base == "profile.json" ||
		base == ".env" ||
		strings.HasSuffix(base, ".env") ||
		strings.HasPrefix(base, ".env.") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".token") ||
		strings.HasSuffix(base, ".pat") ||
		strings.HasSuffix(base, ".secret") ||
		strings.HasPrefix(base, "id_rsa") ||
		strings.HasPrefix(base, "id_ed25519") ||
		strings.HasPrefix(base, "id_ecdsa") ||
		strings.HasPrefix(base, "container_signing")
}

// HasDevcontainerJSON reports whether files contains devcontainer.json or agent-devcontainer/devcontainer.json.
func HasDevcontainerJSON(files map[string]string) bool {
	if len(files) == 0 {
		return false
	}
	if _, ok := files["devcontainer.json"]; ok {
		return true
	}
	if _, ok := files["agent-devcontainer/devcontainer.json"]; ok {
		return true
	}
	for k := range files {
		clean, err := sanitizeDevcontainerRelPath(k)
		if err != nil {
			continue
		}
		if clean == "devcontainer.json" || clean == "agent-devcontainer/devcontainer.json" {
			return true
		}
	}
	return false
}

// ValidateAndSanitizeDevcontainerFiles validates path safety, secret filename bans, duplicate/case collisions,
// file count (<= 256), and total key+value byte budget (<= 1 MiB) on devcontainer_files maps.
func ValidateAndSanitizeDevcontainerFiles(files map[string]string) (map[string]string, error) {
	if len(files) == 0 {
		return map[string]string{}, nil
	}
	if len(files) > MaxDevcontainerFiles {
		return nil, contracts.NewError(
			contracts.ErrInvalidArgument,
			fmt.Sprintf("devcontainer_files contains %d files, exceeding limit of %d", len(files), MaxDevcontainerFiles),
		).WithHint(fmt.Sprintf("Keep .devcontainer/ at or below %d files.", MaxDevcontainerFiles))
	}

	rawKeys := make([]string, 0, len(files))
	for k := range files {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)

	sanitized := make(map[string]string, len(files))
	seenLower := make(map[string]string, len(files))
	totalBytes := 0

	for _, rawKey := range rawKeys {
		val := files[rawKey]
		totalBytes += len(rawKey) + len(val)
		if totalBytes > MaxDevcontainerTotalBytes {
			return nil, contracts.NewError(
				contracts.ErrInvalidArgument,
				fmt.Sprintf("devcontainer_files payload exceeds %d byte limit", MaxDevcontainerTotalBytes),
			).WithHint("Reduce .devcontainer/ file sizes so keys + contents stay at or below 1 MiB.")
		}

		cleanRel, err := sanitizeDevcontainerRelPath(rawKey)
		if err != nil {
			return nil, err
		}
		if IsForbiddenDevcontainerSecretPath(cleanRel) {
			return nil, contracts.NewError(
				contracts.ErrConfigValidation,
				fmt.Sprintf("forbidden secret file %q in devcontainer_files", cleanRel),
			).WithLocation(cleanRel, 0, "").
				WithHint("Remove profile.json, secrets/, .env*, and key or token files from devcontainer_files; configure identity in .devcontainer/agent-devcontainer/profile.json.")
		}

		lower := strings.ToLower(cleanRel)
		if prev, exists := seenLower[lower]; exists {
			return nil, contracts.NewError(
				contracts.ErrInvalidArgument,
				fmt.Sprintf("duplicate or case-colliding devcontainer file path %q (conflicts with %q)", cleanRel, prev),
			).WithLocation(cleanRel, 0, "")
		}
		seenLower[lower] = cleanRel
		sanitized[cleanRel] = val
	}

	return sanitized, nil
}

func sanitizeDevcontainerRelPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", contracts.NewError(contracts.ErrPathEscape, "devcontainer file path contains NUL byte")
	}
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if norm == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "empty devcontainer file path is forbidden")
	}
	if strings.HasPrefix(norm, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("absolute devcontainer file path %q is forbidden", raw))
	}
	if hasWindowsDrivePrefix(norm) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("drive-prefixed devcontainer file path %q is forbidden", raw))
	}
	if strings.HasSuffix(norm, "/") {
		return "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("devcontainer file path %q must name a file, not a directory", raw))
	}

	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("path traversal %q is forbidden", raw))
		}
		if strings.EqualFold(seg, ".git") {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf(".git/ path %q is forbidden", raw))
		}
	}

	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe devcontainer file path %q", raw))
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." || strings.EqualFold(seg, ".git") {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe devcontainer file path %q", raw))
		}
	}
	return cleaned, nil
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// ComputeDevcontainerSHA256 computes a deterministic SHA-256 digest over sorted keys and file contents.
func ComputeDevcontainerSHA256(files map[string]string) string {
	if len(files) == 0 {
		return ""
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	var lenBuf [8]byte
	for _, k := range keys {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(k)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(k))

		v := files[k]
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(v)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(v))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ReadFilteredDevcontainerDir reads repoRoot/.devcontainer/ while stripping .git/, profile.json, secrets/,
// and forbidden secret files, and rejecting any symlink with ERR_PATH_ESCAPE.
func ReadFilteredDevcontainerDir(repoRoot string) (map[string]string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return map[string]string{}, nil
	}
	dcDir := filepath.Join(repoRoot, ".devcontainer")
	info, err := os.Lstat(dcDir)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "stat .devcontainer directory", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, contracts.NewError(contracts.ErrPathEscape, ".devcontainer must not be a symlink").WithLocation(dcDir, 0, "")
	}
	if !info.IsDir() {
		return nil, contracts.NewError(contracts.ErrConfigValidation, ".devcontainer must be a directory").WithLocation(dcDir, 0, "")
	}

	out := map[string]string{}
	err = filepath.WalkDir(dcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dcDir {
			return nil
		}
		rel, err := filepath.Rel(dcDir, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)

		if d.Type()&os.ModeSymlink != 0 {
			return contracts.NewError(
				contracts.ErrPathEscape,
				fmt.Sprintf("symlink %q inside .devcontainer is forbidden", slashRel),
			).WithLocation(p, 0, "")
		}
		if d.IsDir() {
			if strings.EqualFold(d.Name(), ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return contracts.NewError(
				contracts.ErrPathEscape,
				fmt.Sprintf("non-regular file %q inside .devcontainer is forbidden", slashRel),
			).WithLocation(p, 0, "")
		}
		for _, seg := range strings.Split(slashRel, "/") {
			if strings.EqualFold(seg, ".git") {
				return nil
			}
		}
		if IsForbiddenDevcontainerSecretPath(slashRel) {
			return nil
		}

		data, err := os.ReadFile(p)
		if err != nil {
			return contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("read .devcontainer file %q", slashRel), err).
				WithLocation(p, 0, "")
		}
		out[slashRel] = string(data)
		return nil
	})
	if err != nil {
		if _, ok := contracts.AsEngineError(err); ok {
			return nil, err
		}
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "walk .devcontainer directory", err)
	}
	return out, nil
}

// UnpackDevcontainerFiles validates files and writes them as regular 0644 files under destDir without following symlinks.
func UnpackDevcontainerFiles(destDir string, files map[string]string) error {
	if strings.TrimSpace(destDir) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "destination directory is required")
	}
	sanitized, err := ValidateAndSanitizeDevcontainerFiles(files)
	if err != nil {
		return err
	}

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "resolve destination directory", err)
	}
	if err := ensureRealDir(absDest); err != nil {
		return err
	}

	keys := make([]string, 0, len(sanitized))
	for k := range sanitized {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		parts := strings.Split(rel, "/")
		cur := absDest
		for _, dirSeg := range parts[:len(parts)-1] {
			cur = filepath.Join(cur, dirSeg)
			info, err := os.Lstat(cur)
			if os.IsNotExist(err) {
				if mkErr := os.Mkdir(cur, 0o755); mkErr != nil {
					return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create directory %q", rel), mkErr)
				}
				continue
			}
			if err != nil {
				return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stat directory %q", rel), err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("symlink directory %q inside destination is forbidden", rel)).
					WithLocation(cur, 0, "")
			}
			if !info.IsDir() {
				return contracts.NewError(contracts.ErrConfigValidation, fmt.Sprintf("non-directory %q conflicts with file %q", cur, rel)).
					WithLocation(cur, 0, "")
			}
		}

		target := filepath.Join(cur, parts[len(parts)-1])
		relCheck, err := filepath.Rel(absDest, target)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
			return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("target path %q escapes destination directory", rel))
		}
		if info, err := os.Lstat(target); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("refusing to overwrite symlink %q", rel)).
					WithLocation(target, 0, "")
			}
			if info.IsDir() {
				return contracts.NewError(contracts.ErrConfigValidation, fmt.Sprintf("target %q is a directory", rel)).
					WithLocation(target, 0, "")
			}
		} else if !os.IsNotExist(err) {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stat target %q", rel), err)
		}

		if err := os.WriteFile(target, []byte(sanitized[rel]), 0o644); err != nil {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("write devcontainer file %q", rel), err)
		}
	}

	return nil
}

func ensureRealDir(absDir string) error {
	info, err := os.Lstat(absDir)
	if os.IsNotExist(err) {
		if mkErr := os.MkdirAll(absDir, 0o755); mkErr != nil {
			return contracts.WrapError(contracts.ErrInternal, "create destination directory", mkErr)
		}
		return nil
	}
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "stat destination directory", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return contracts.NewError(contracts.ErrPathEscape, "destination directory must not be a symlink").
			WithLocation(absDir, 0, "")
	}
	if !info.IsDir() {
		return contracts.NewError(contracts.ErrConfigValidation, "destination path must be a directory").
			WithLocation(absDir, 0, "")
	}
	return nil
}

// ValidateDevcontainerBuildPaths validates build.context, build.dockerfile, top-level dockerFile, context,
// dockerComposeFile, and Compose services.*.build (string, context, dockerfile) in dcDir against allowedRoot.
// Absolute paths, $-prefixed paths, drive-letter paths, and any path escaping allowedRoot are rejected with ERR_PATH_ESCAPE.
func ValidateDevcontainerBuildPaths(dcDir string, allowedRoot string) error {
	if strings.TrimSpace(dcDir) == "" || strings.TrimSpace(allowedRoot) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "dcDir and allowedRoot are required")
	}
	absDC, err := filepath.Abs(dcDir)
	if err != nil {
		return contracts.WrapError(contracts.ErrConfigValidation, "resolve devcontainer directory", err)
	}
	absAllowed, err := filepath.Abs(allowedRoot)
	if err != nil {
		return contracts.WrapError(contracts.ErrConfigValidation, "resolve allowed root", err)
	}

	if info, err := os.Lstat(absDC); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(contracts.ErrPathEscape, ".devcontainer must not be a symlink").WithLocation(absDC, 0, "")
		}
		if !info.IsDir() {
			return contracts.NewError(contracts.ErrConfigValidation, ".devcontainer must be a directory").WithLocation(absDC, 0, "")
		}
	} else if !os.IsNotExist(err) {
		return contracts.WrapError(contracts.ErrConfigValidation, "stat .devcontainer directory", err)
	}

	candidates := []string{
		filepath.Join(absDC, "devcontainer.json"),
		filepath.Join(absDC, "agent-devcontainer", "devcontainer.json"),
	}

	for _, jsonPath := range candidates {
		info, err := os.Lstat(jsonPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return contracts.WrapError(contracts.ErrConfigValidation, "stat devcontainer.json", err).WithLocation(jsonPath, 0, "")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(contracts.ErrPathEscape, "devcontainer.json must not be a symlink").WithLocation(jsonPath, 0, "")
		}
		rawBytes, err := os.ReadFile(jsonPath)
		if err != nil {
			return contracts.WrapError(contracts.ErrConfigValidation, "read devcontainer.json", err).WithLocation(jsonPath, 0, "")
		}
		rawMap, err := ParseJSONCMap(rawBytes)
		if err != nil {
			return contracts.WrapError(contracts.ErrConfigValidation, "parse devcontainer.json", err).WithLocation(jsonPath, 0, "")
		}
		if err := validateJSONBuildPaths(rawMap, filepath.Dir(jsonPath), absAllowed, jsonPath); err != nil {
			return err
		}
	}

	return nil
}

func validateJSONBuildPaths(rawMap map[string]any, jsonDirAbs, allowedRootAbs, jsonFile string) error {
	if bRaw, ok := rawMap["build"].(map[string]any); ok {
		if ctx, ok := bRaw["context"].(string); ok && strings.TrimSpace(ctx) != "" {
			if _, err := validateBuildPathWithinRoot(jsonDirAbs, ctx, allowedRootAbs, jsonFile, "build.context"); err != nil {
				return err
			}
		}
		if df, ok := bRaw["dockerfile"].(string); ok && strings.TrimSpace(df) != "" {
			if _, err := validateBuildPathWithinRoot(jsonDirAbs, df, allowedRootAbs, jsonFile, "build.dockerfile"); err != nil {
				return err
			}
		}
	}
	if df, ok := rawMap["dockerFile"].(string); ok && strings.TrimSpace(df) != "" {
		if _, err := validateBuildPathWithinRoot(jsonDirAbs, df, allowedRootAbs, jsonFile, "dockerFile"); err != nil {
			return err
		}
	}
	if ctx, ok := rawMap["context"].(string); ok && strings.TrimSpace(ctx) != "" {
		if _, err := validateBuildPathWithinRoot(jsonDirAbs, ctx, allowedRootAbs, jsonFile, "context"); err != nil {
			return err
		}
	}

	for _, cf := range toStringSlice(rawMap["dockerComposeFile"]) {
		if strings.TrimSpace(cf) == "" {
			continue
		}
		composeAbs, err := validateBuildPathWithinRoot(jsonDirAbs, cf, allowedRootAbs, jsonFile, "dockerComposeFile")
		if err != nil {
			return err
		}
		if err := validateComposeFileBuildPaths(composeAbs, allowedRootAbs); err != nil {
			return err
		}
	}
	return nil
}

func validateComposeFileBuildPaths(composeAbs, allowedRootAbs string) error {
	info, err := os.Lstat(composeAbs)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("stat compose file %q", composeAbs), err).
			WithLocation(composeAbs, 0, "dockerComposeFile")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("compose file %q must not be a symlink", composeAbs)).
			WithLocation(composeAbs, 0, "dockerComposeFile")
	}
	raw, err := os.ReadFile(composeAbs)
	if err != nil {
		return contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("read compose file %q", composeAbs), err).
			WithLocation(composeAbs, 0, "dockerComposeFile")
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("parse compose file %q", composeAbs), err).
			WithLocation(composeAbs, 0, "")
	}
	svcs, ok := doc["services"].(map[string]any)
	if !ok {
		return nil
	}

	composeDir := filepath.Dir(composeAbs)
	svcNames := make([]string, 0, len(svcs))
	for name := range svcs {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)

	for _, svcName := range svcNames {
		svcMap, ok := svcs[svcName].(map[string]any)
		if !ok || svcMap == nil {
			continue
		}
		bVal, exists := svcMap["build"]
		if !exists || bVal == nil {
			continue
		}
		switch bv := bVal.(type) {
		case string:
			if strings.TrimSpace(bv) != "" {
				if _, err := validateBuildPathWithinRoot(composeDir, bv, allowedRootAbs, composeAbs, "services."+svcName+".build"); err != nil {
					return err
				}
			}
		case map[string]any:
			if ctx, ok := bv["context"].(string); ok && strings.TrimSpace(ctx) != "" {
				if _, err := validateBuildPathWithinRoot(composeDir, ctx, allowedRootAbs, composeAbs, "services."+svcName+".build.context"); err != nil {
					return err
				}
			}
			if df, ok := bv["dockerfile"].(string); ok && strings.TrimSpace(df) != "" {
				if _, err := validateBuildPathWithinRoot(composeDir, df, allowedRootAbs, composeAbs, "services."+svcName+".build.dockerfile"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateBuildPathWithinRoot(baseDirAbs, rawPath, allowedRootAbs, file, key string) (string, error) {
	if strings.ContainsRune(rawPath, 0) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path contains NUL byte", key)).
			WithLocation(file, 0, key)
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") || filepath.IsAbs(trimmed) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path %q must be relative, not absolute", key, rawPath)).
			WithLocation(file, 0, key)
	}
	if hasWindowsDrivePrefix(trimmed) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path %q must not use a drive prefix", key, rawPath)).
			WithLocation(file, 0, key)
	}
	if strings.Contains(trimmed, "$") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path %q must not use variable expansion", key, rawPath)).
			WithLocation(file, 0, key)
	}

	norm := strings.ReplaceAll(trimmed, "\\", "/")
	joined := filepath.Clean(filepath.Join(baseDirAbs, filepath.FromSlash(norm)))
	rel, err := filepath.Rel(allowedRootAbs, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path %q resolves outside allowed root", key, rawPath)).
			WithLocation(file, 0, key)
	}

	if rel != "." {
		cur := allowedRootAbs
		for _, seg := range strings.Split(rel, string(filepath.Separator)) {
			if seg == "" || seg == "." {
				continue
			}
			cur = filepath.Join(cur, seg)
			info, lerr := os.Lstat(cur)
			if lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("%s path %q traverses symlink", key, rawPath)).
					WithLocation(file, 0, key)
			}
		}
	}

	return joined, nil
}
