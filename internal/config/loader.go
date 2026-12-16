package config

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

// Loader implements contracts.ConfigLoader for JSONC discovery, path normalization, and deep merge.
type Loader struct{}

// NewLoader constructs a new config Loader.
func NewLoader() *Loader {
	return &Loader{}
}

// Discover loads standalone, base+overlay, or inline devcontainer configs and all referenced compose files.
func (l *Loader) Discover(_ context.Context, projectRoot string, inlineJSON string) (*contracts.DiscoveredConfig, error) {
	if strings.TrimSpace(inlineJSON) != "" {
		return l.discoverInline(inlineJSON)
	}
	if strings.TrimSpace(projectRoot) == "" {
		return nil, contracts.NewDevcontainerMissingError("no devcontainer.json found: project root is empty")
	}

	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "resolve project root", err)
	}

	basePath := filepath.Join(absRoot, ".devcontainer", "devcontainer.json")
	overlayPath := filepath.Join(absRoot, ".devcontainer", "agent-devcontainer", "devcontainer.json")

	baseBytes, baseErr := os.ReadFile(basePath)
	overlayBytes, overlayErr := os.ReadFile(overlayPath)

	hasBase := baseErr == nil
	hasOverlay := overlayErr == nil

	if !hasBase && !hasOverlay {
		return nil, contracts.NewDevcontainerMissingError(
			fmt.Sprintf("no devcontainer.json found in %s", filepath.Join(absRoot, ".devcontainer")),
		).WithLocation(overlayPath, 0, "")
	}

	out := &contracts.DiscoveredConfig{
		ProjectRoot: absRoot,
	}

	mergedRaw := map[string]any{}

	if hasBase {
		out.BaseConfigPath = basePath
		out.Sources = append(out.Sources, contracts.ConfigSource{
			Path:     basePath,
			RawBytes: baseBytes,
		})
		baseMap, err := ParseJSONCMap(baseBytes)
		if err != nil {
			return nil, contracts.WrapError(contracts.ErrConfigValidation, "parse base devcontainer.json", err).
				WithLocation(basePath, 0, "")
		}
		normalizeRelativePathsInMap(baseMap, filepath.Dir(basePath))
		mergedRaw = deepMergeMaps(mergedRaw, baseMap)
	}

	if hasOverlay {
		out.OverlayConfigPath = overlayPath
		out.Sources = append(out.Sources, contracts.ConfigSource{
			Path:     overlayPath,
			RawBytes: overlayBytes,
		})
		overlayMap, err := ParseJSONCMap(overlayBytes)
		if err != nil {
			return nil, contracts.WrapError(contracts.ErrConfigValidation, "parse agent-devcontainer/devcontainer.json", err).
				WithLocation(overlayPath, 0, "")
		}
		normalizeRelativePathsInMap(overlayMap, filepath.Dir(overlayPath))
		mergedRaw = deepMergeMaps(mergedRaw, overlayMap)
	}

	cfg, err := decodeDevcontainerMap(mergedRaw)
	if err != nil {
		return nil, err
	}
	out.Merged = cfg
	out.ComposeFiles = append([]string(nil), cfg.DockerComposeFile...)
	out.AdditionalRepos = extractAdditionalRepos(cfg)

	for _, composePath := range out.ComposeFiles {
		if err := validateDiscoveredComposePath(absRoot, composePath); err != nil {
			return nil, err
		}
		rawYAML, err := os.ReadFile(composePath)
		if err != nil {
			return nil, contracts.WrapError(
				contracts.ErrConfigValidation,
				fmt.Sprintf("read referenced dockerComposeFile %q", composePath),
				err,
			).WithLocation(composePath, 0, "dockerComposeFile")
		}
		out.Sources = append(out.Sources, contracts.ConfigSource{
			Path:     composePath,
			RawBytes: rawYAML,
			IsYAML:   true,
		})
	}

	return out, nil
}

func validateDiscoveredComposePath(absRoot, composePath string) error {
	if strings.Contains(composePath, "$") || !filepath.IsAbs(composePath) {
		return contracts.NewError(
			contracts.ErrPathEscape,
			fmt.Sprintf("dockerComposeFile %q must be a resolved path inside project root", composePath),
		).WithLocation(composePath, 0, "dockerComposeFile")
	}
	cleanCompose := filepath.Clean(composePath)
	rel, err := filepath.Rel(absRoot, cleanCompose)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return contracts.NewError(
			contracts.ErrPathEscape,
			fmt.Sprintf("dockerComposeFile %q escapes project root", composePath),
		).WithLocation(composePath, 0, "dockerComposeFile")
	}
	cur := absRoot
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(
				contracts.ErrPathEscape,
				fmt.Sprintf("dockerComposeFile %q traverses or targets a symlink", composePath),
			).WithLocation(composePath, 0, "dockerComposeFile")
		}
	}
	return nil
}

func (l *Loader) discoverInline(inlineJSON string) (*contracts.DiscoveredConfig, error) {
	rawMap, err := ParseJSONCMap([]byte(inlineJSON))
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "parse inline devcontainer.json", err).
			WithLocation("<inline>", 0, "")
	}
	cfg, err := decodeDevcontainerMap(rawMap)
	if err != nil {
		return nil, err
	}
	return &contracts.DiscoveredConfig{
		InlineJSON:      inlineJSON,
		Merged:          cfg,
		ComposeFiles:    append([]string(nil), cfg.DockerComposeFile...),
		AdditionalRepos: extractAdditionalRepos(cfg),
		Sources: []contracts.ConfigSource{
			{
				Path:     "<inline>",
				RawBytes: []byte(inlineJSON),
				IsInline: true,
			},
		},
	}, nil
}

// normalizeRelativePathsInMap resolves build.dockerfile, build.context, dockerFile, context,
// and dockerComposeFile entries relative to baseDir before merging.
// It intentionally never touches initializeCommand.
func normalizeRelativePathsInMap(m map[string]any, baseDir string) {
	if buildRaw, ok := m["build"].(map[string]any); ok {
		if df, ok := buildRaw["dockerfile"].(string); ok && df != "" {
			buildRaw["dockerfile"] = resolveRelPath(baseDir, df)
		}
		if ctx, ok := buildRaw["context"].(string); ok && ctx != "" {
			buildRaw["context"] = resolveRelPath(baseDir, ctx)
		}
	}
	if df, ok := m["dockerFile"].(string); ok && df != "" {
		m["dockerFile"] = resolveRelPath(baseDir, df)
	}
	if ctx, ok := m["context"].(string); ok && ctx != "" {
		m["context"] = resolveRelPath(baseDir, ctx)
	}
	if dcf, exists := m["dockerComposeFile"]; exists {
		switch v := dcf.(type) {
		case string:
			if v != "" {
				m["dockerComposeFile"] = []any{resolveRelPath(baseDir, v)}
			}
		case []any:
			norm := make([]any, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok && s != "" {
					norm = append(norm, resolveRelPath(baseDir, s))
				}
			}
			m["dockerComposeFile"] = norm
		}
	}
}

func resolveRelPath(baseDir, p string) string {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "$") {
		return p
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func deepMergeMaps(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = cloneValue(v)
	}
	for k, ov := range overlay {
		bv, exists := out[k]
		if !exists {
			out[k] = cloneValue(ov)
			continue
		}
		bMap, bIsMap := bv.(map[string]any)
		oMap, oIsMap := ov.(map[string]any)
		if bIsMap && oIsMap {
			out[k] = deepMergeMaps(bMap, oMap)
			continue
		}
		bArr, bIsArr := bv.([]any)
		oArr, oIsArr := ov.([]any)
		if bIsArr && oIsArr && shouldMergeArrayKey(k) {
			out[k] = mergeArraysDedup(bArr, oArr)
			continue
		}
		out[k] = cloneValue(ov)
	}
	return out
}

func shouldMergeArrayKey(key string) bool {
	switch key {
	case "mounts", "forwardPorts", "dockerComposeFile", "runServices",
		"runArgs", "capAdd", "securityOpt", "cacheFrom", "options",
		"firewallExtraDomains", "dataVolumes":
		return true
	default:
		return false
	}
}

func mergeArraysDedup(a, b []any) []any {
	out := make([]any, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, item := range append(append([]any(nil), a...), b...) {
		raw, err := json.Marshal(item)
		key := string(raw)
		if err != nil {
			key = fmt.Sprintf("%v", item)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cloneValue(item))
	}
	return out
}

func cloneValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(tv))
		for k, val := range tv {
			cp[k] = cloneValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, val := range tv {
			cp[i] = cloneValue(val)
		}
		return cp
	default:
		return v
	}
}

func decodeDevcontainerMap(raw map[string]any) (*contracts.DevcontainerConfig, error) {
	cfg := &contracts.DevcontainerConfig{
		Raw: raw,
	}

	cfg.Name, _ = raw["name"].(string)
	cfg.Image, _ = raw["image"].(string)
	cfg.Service, _ = raw["service"].(string)
	cfg.WorkspaceFolder, _ = raw["workspaceFolder"].(string)
	cfg.WorkspaceMount, _ = raw["workspaceMount"].(string)
	cfg.RemoteUser, _ = raw["remoteUser"].(string)
	cfg.ContainerUser, _ = raw["containerUser"].(string)
	cfg.InitializeCommand = raw["initializeCommand"]
	cfg.OnCreateCommand = raw["onCreateCommand"]
	cfg.UpdateContentCommand = raw["updateContentCommand"]
	cfg.PostCreateCommand = raw["postCreateCommand"]
	cfg.PostStartCommand = raw["postStartCommand"]
	cfg.PostAttachCommand = raw["postAttachCommand"]

	if priv, ok := raw["privileged"].(bool); ok {
		cfg.Privileged = &priv
	}

	cfg.RunServices = toStringSlice(raw["runServices"])
	cfg.RunArgs = toStringSlice(raw["runArgs"])
	cfg.CapAdd = toStringSlice(raw["capAdd"])
	cfg.SecurityOpt = toStringSlice(raw["securityOpt"])
	cfg.DockerComposeFile = toStringSlice(raw["dockerComposeFile"])
	cfg.ContainerEnv = toStringMap(raw["containerEnv"])
	cfg.RemoteEnv = toStringMap(raw["remoteEnv"])

	if feat, ok := raw["features"].(map[string]any); ok {
		cfg.Features = feat
	}

	// Build config (including top-level legacy dockerFile/context fallback).
	if bRaw, ok := raw["build"].(map[string]any); ok {
		bc := &contracts.BuildConfig{
			Args:      toStringMap(bRaw["args"]),
			CacheFrom: toStringSlice(bRaw["cacheFrom"]),
			Options:   toStringSlice(bRaw["options"]),
		}
		bc.Dockerfile, _ = bRaw["dockerfile"].(string)
		bc.Context, _ = bRaw["context"].(string)
		bc.Target, _ = bRaw["target"].(string)
		cfg.Build = bc
	} else if df, ok := raw["dockerFile"].(string); ok && df != "" {
		bc := &contracts.BuildConfig{Dockerfile: df}
		bc.Context, _ = raw["context"].(string)
		cfg.Build = bc
	}

	// Mounts.
	if mountsRaw, ok := raw["mounts"].([]any); ok {
		for _, item := range mountsRaw {
			cfg.Mounts = append(cfg.Mounts, ParseMountSpec(item))
		}
	}

	// ForwardPorts.
	if portsRaw, ok := raw["forwardPorts"].([]any); ok {
		for _, item := range portsRaw {
			if ps, ok := parsePortSpec(item); ok {
				cfg.ForwardPorts = append(cfg.ForwardPorts, ps)
			}
		}
	}

	// HostRequirements.
	hr := &contracts.HostRequirements{
		MemoryBytes: DefaultSlotMemoryBytes,
	}
	if hrRaw, ok := raw["hostRequirements"].(map[string]any); ok {
		if rawCPUs, exists := hrRaw["cpus"]; exists && rawCPUs != nil {
			cpus, ok := toFloat64(rawCPUs)
			if !ok || math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus <= 0 {
				return nil, contracts.NewError(
					contracts.ErrConfigValidation,
					fmt.Sprintf("invalid hostRequirements.cpus value %v: must be a positive finite number", rawCPUs),
				).WithLocation("", 0, "hostRequirements.cpus").
					WithHint("Use a positive number of CPU cores such as 2 or 1.5.")
			}
			hr.CPUs = cpus
		}
		hr.Storage, _ = hrRaw["storage"].(string)
		if mem, ok := hrRaw["memory"].(string); ok && strings.TrimSpace(mem) != "" {
			hr.Memory = mem
			bytesVal, err := ParseMemoryBytes(mem)
			if err != nil {
				return nil, contracts.WrapError(contracts.ErrConfigValidation, err.Error(), err).
					WithLocation("", 0, "hostRequirements.memory").
					WithHint("Use a positive size such as \"2gb\", \"4gb\", or \"512mb\".")
			}
			hr.MemoryBytes = bytesVal
		}
	}
	cfg.HostRequirements = hr

	// Customizations.
	if custRaw, ok := raw["customizations"].(map[string]any); ok {
		cust := &contracts.Customizations{
			Extra: map[string]any{},
		}
		for k, v := range custRaw {
			switch k {
			case "codespaces":
				if csMap, ok := v.(map[string]any); ok {
					cs := &contracts.CodespacesCustomizations{
						Repositories: map[string]contracts.CodespacesRepoConfig{},
					}
					if reposMap, ok := csMap["repositories"].(map[string]any); ok {
						for slug, repoVal := range reposMap {
							rc := contracts.CodespacesRepoConfig{}
							if rMap, ok := repoVal.(map[string]any); ok {
								if pMap, ok := rMap["permissions"].(map[string]any); ok {
									rc.Permissions.Contents, _ = pMap["contents"].(string)
								}
							}
							cs.Repositories[slug] = rc
						}
					}
					cust.Codespaces = cs
				}
			case "agentDevcontainer":
				if adMap, ok := v.(map[string]any); ok {
					cust.AgentDevcontainer = &contracts.AgentDevcontainerCustomizations{
						FirewallExtraDomains: toStringSlice(adMap["firewallExtraDomains"]),
						DataVolumes:          toStringSlice(adMap["dataVolumes"]),
					}
				}
			default:
				cust.Extra[k] = v
			}
		}
		cfg.Customizations = cust
	}

	return cfg, nil
}

// ParseMountSpec normalizes a devcontainer.json string or object mount specification.
func ParseMountSpec(v any) contracts.MountSpec {
	switch tv := v.(type) {
	case string:
		ms := contracts.MountSpec{Raw: tv}
		for _, part := range strings.Split(tv, ",") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 1 {
				if kv[0] == "readonly" || kv[0] == "ro" {
					ms.ReadOnly = true
				}
				continue
			}
			k := strings.ToLower(strings.TrimSpace(kv[0]))
			val := strings.TrimSpace(kv[1])
			switch k {
			case "type":
				ms.Type = strings.ToLower(val)
			case "source", "src":
				ms.Source = val
			case "target", "dst", "destination":
				ms.Target = val
			case "readonly", "ro":
				ms.ReadOnly = val == "true" || val == "1"
			}
		}
		return ms
	case map[string]any:
		ms := contracts.MountSpec{IsObject: true}
		if t, ok := tv["type"].(string); ok {
			ms.Type = strings.ToLower(t)
		}
		if s, ok := tv["source"].(string); ok {
			ms.Source = s
		}
		if t, ok := tv["target"].(string); ok {
			ms.Target = t
		}
		if ro, ok := tv["readOnly"].(bool); ok {
			ms.ReadOnly = ro
		}
		return ms
	default:
		return contracts.MountSpec{}
	}
}

func parsePortSpec(v any) (contracts.PortSpec, bool) {
	switch tv := v.(type) {
	case json.Number:
		if n, err := tv.Int64(); err == nil && n > 0 && n <= 65535 {
			return contracts.PortSpec{Port: int(n), Raw: v}, true
		}
	case float64:
		if tv > 0 && tv <= 65535 {
			return contracts.PortSpec{Port: int(tv), Raw: v}, true
		}
	case int:
		if tv > 0 && tv <= 65535 {
			return contracts.PortSpec{Port: tv, Raw: v}, true
		}
	case string:
		s := strings.TrimSpace(tv)
		if idx := strings.LastIndex(s, ":"); idx >= 0 {
			s = s[idx+1:]
		}
		if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 65535 {
			return contracts.PortSpec{Port: n, Raw: v}, true
		}
	}
	return contracts.PortSpec{}, false
}

func extractAdditionalRepos(cfg *contracts.DevcontainerConfig) []contracts.AdditionalRepoSpec {
	if cfg == nil || cfg.Customizations == nil || cfg.Customizations.Codespaces == nil {
		return nil
	}
	repos := cfg.Customizations.Codespaces.Repositories
	if len(repos) == 0 {
		return nil
	}
	slugs := make([]string, 0, len(repos))
	for slug := range repos {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	out := make([]contracts.AdditionalRepoSpec, 0, len(slugs))
	for _, slug := range slugs {
		rc := repos[slug]
		mode := contracts.RepoModeRO
		if strings.EqualFold(strings.TrimSpace(rc.Permissions.Contents), "write") {
			mode = contracts.RepoModeRW
		}
		parts := strings.Split(strings.TrimSuffix(slug, ".git"), "/")
		name := parts[len(parts)-1]
		out = append(out, contracts.AdditionalRepoSpec{
			RepoSlug: slug,
			Name:     name,
			Mode:     mode,
		})
	}
	return out
}

func toStringSlice(v any) []string {
	switch tv := v.(type) {
	case string:
		if tv == "" {
			return nil
		}
		return []string{tv}
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), tv...)
	default:
		return nil
	}
}

func toStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		} else if val != nil {
			out[k] = fmt.Sprintf("%v", val)
		}
	}
	return out
}

func toFloat64(v any) (float64, bool) {
	switch tv := v.(type) {
	case json.Number:
		f, err := tv.Float64()
		return f, err == nil
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	default:
		return 0, false
	}
}