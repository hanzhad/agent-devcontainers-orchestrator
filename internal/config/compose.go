package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

// GenerateSlotConfig writes sanitized compose copies, an engine override compose layer,
// and a normalized devcontainer.json under STATE_DIR/generated/<slot_id>/.
func (l *Loader) GenerateSlotConfig(_ context.Context, discovered *contracts.DiscoveredConfig, opts contracts.ComposeGenOptions) (*contracts.SanitizedComposePlan, error) {
	if discovered == nil || discovered.Merged == nil {
		return nil, contracts.NewError(contracts.ErrConfigValidation, "discovered configuration is nil")
	}
	if strings.TrimSpace(opts.SlotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	if strings.TrimSpace(opts.StateDir) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "state_dir is required")
	}

	slotDir := filepath.Join(opts.StateDir, "generated", opts.SlotID)
	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create slot generated config dir", err)
	}

	mainRepo := opts.MainRepoName
	if mainRepo == "" {
		mainRepo = "workspace"
	}
	workspaceFolder := "/workspaces/" + mainRepo

	proxyURL := ""
	if opts.GatewayHost != "" && opts.GatewayPort > 0 {
		proxyURL = fmt.Sprintf("http://%s:%d", opts.GatewayHost, opts.GatewayPort)
	}

	plan := &contracts.SanitizedComposePlan{
		SlotDir:              slotDir,
		DevcontainerJSONPath: filepath.Join(slotDir, "devcontainer.json"),
		MergedConfig:         discovered.Merged,
	}

	// Copy raw map so we do not mutate caller's discovered config.
	outConfig := cloneValue(discovered.Merged.Raw).(map[string]any)
	if outConfig == nil {
		outConfig = map[string]any{}
	}
	delete(outConfig, "initializeCommand")
	outConfig["workspaceFolder"] = workspaceFolder

	if len(discovered.ComposeFiles) > 0 {
		serviceNames := map[string]struct{}{}
		sanitizedRelNames := make([]string, 0, len(discovered.ComposeFiles)+1)

		for idx, srcPath := range discovered.ComposeFiles {
			rawBytes, err := os.ReadFile(srcPath)
			if err != nil {
				return nil, contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("read compose file %q", srcPath), err)
			}
			sanitizedBytes, svcs, err := sanitizeComposeYAML(rawBytes, filepath.Dir(srcPath))
			if err != nil {
				return nil, contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("sanitize compose file %q", srcPath), err)
			}
			for _, s := range svcs {
				serviceNames[s] = struct{}{}
			}
			outName := fmt.Sprintf("compose-%02d-%s", idx, filepath.Base(srcPath))
			outPath := filepath.Join(slotDir, outName)
			if err := os.WriteFile(outPath, sanitizedBytes, 0o644); err != nil {
				return nil, contracts.WrapError(contracts.ErrInternal, "write sanitized compose file", err)
			}
			plan.SanitizedComposeFiles = append(plan.SanitizedComposeFiles, outPath)
			sanitizedRelNames = append(sanitizedRelNames, outName)
		}

		primaryService := discovered.Merged.Service
		if primaryService == "" {
			sortedSvcs := make([]string, 0, len(serviceNames))
			for s := range serviceNames {
				sortedSvcs = append(sortedSvcs, s)
			}
			sort.Strings(sortedSvcs)
			if len(sortedSvcs) > 0 {
				primaryService = sortedSvcs[0]
			}
		}

		overrideBytes, err := buildEngineOverrideCompose(serviceNames, primaryService, workspaceFolder, proxyURL, opts)
		if err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "build engine override compose file", err)
		}
		overrideName := "docker-compose.engine-override.yml"
		overridePath := filepath.Join(slotDir, overrideName)
		if err := os.WriteFile(overridePath, overrideBytes, 0o644); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write engine override compose file", err)
		}
		plan.OverrideComposeFile = overridePath
		sanitizedRelNames = append(sanitizedRelNames, overrideName)

		composeList := make([]any, 0, len(sanitizedRelNames))
		for _, n := range sanitizedRelNames {
			composeList = append(composeList, n)
		}
		outConfig["dockerComposeFile"] = composeList
	} else {
		if opts.WorkspaceVolume != "" {
			outConfig["workspaceMount"] = fmt.Sprintf("source=%s,target=/workspaces,type=volume", opts.WorkspaceVolume)
		}
		injectProxyEnvInJSON(outConfig, proxyURL, opts.GatewayHost)
		injectRunArgsInJSON(outConfig, opts)
	}

	jsonBytes, err := json.MarshalIndent(outConfig, "", "  ")
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "marshal slot devcontainer.json", err)
	}
	jsonBytes = append(jsonBytes, '\n')
	if err := os.WriteFile(plan.DevcontainerJSONPath, jsonBytes, 0o644); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "write slot devcontainer.json", err)
	}

	return plan, nil
}

func sanitizeComposeYAML(raw []byte, srcDir string) ([]byte, []string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}

	var serviceNames []string
	if svcs, ok := doc["services"].(map[string]any); ok {
		for svcName, svcVal := range svcs {
			serviceNames = append(serviceNames, svcName)
			svcMap, ok := svcVal.(map[string]any)
			if !ok || svcMap == nil {
				continue
			}
			// Strip static host ports, custom networks, and disallowed escape fields.
			delete(svcMap, "ports")
			delete(svcMap, "networks")
			delete(svcMap, "privileged")
			delete(svcMap, "network_mode")
			delete(svcMap, "pid")
			delete(svcMap, "ipc")
			delete(svcMap, "userns_mode")
			delete(svcMap, "cgroup")
			delete(svcMap, "uts")
			delete(svcMap, "volumes_from")
			delete(svcMap, "env_file")
			delete(svcMap, "devices")
			delete(svcMap, "cap_add")
			delete(svcMap, "security_opt")
			delete(svcMap, "extends")

			// Normalize relative build context/dockerfile against original compose file directory.
			if b, ok := svcMap["build"]; ok {
				switch bv := b.(type) {
				case string:
					svcMap["build"] = resolveRelPath(srcDir, bv)
				case map[string]any:
					if ctx, ok := bv["context"].(string); ok && ctx != "" {
						bv["context"] = resolveRelPath(srcDir, ctx)
					}
					if df, ok := bv["dockerfile"].(string); ok && df != "" {
						bv["dockerfile"] = resolveRelPath(srcDir, df)
					}
					delete(bv, "additional_contexts")
				}
			}
		}
	}

	delete(doc, "networks")

	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	return out, serviceNames, nil
}

func buildEngineOverrideCompose(serviceNames map[string]struct{}, primaryService, workspaceFolder, proxyURL string, opts contracts.ComposeGenOptions) ([]byte, error) {
	sortedSvcs := make([]string, 0, len(serviceNames))
	for s := range serviceNames {
		sortedSvcs = append(sortedSvcs, s)
	}
	sort.Strings(sortedSvcs)

	services := make(map[string]any, len(sortedSvcs))
	for _, svcName := range sortedSvcs {
		labels := map[string]any{
			"agent-devcontainer.slot": opts.SlotID,
		}
		if opts.InstanceID != "" {
			labels["ado.instance"] = opts.InstanceID
		}
		if opts.Revision != "" {
			labels["org.opencontainers.image.revision"] = opts.Revision
		}

		noProxy := "localhost,127.0.0.1,::1"
		if opts.GatewayHost != "" {
			noProxy += "," + opts.GatewayHost
		}
		env := map[string]any{
			"NO_PROXY": noProxy,
			"no_proxy": noProxy,
		}
		if proxyURL != "" {
			env["HTTP_PROXY"] = proxyURL
			env["HTTPS_PROXY"] = proxyURL
			env["http_proxy"] = proxyURL
			env["https_proxy"] = proxyURL
		}
		if opts.GatewayHost != "" {
			env["ADO_GITHUB_API_URL"] = fmt.Sprintf("http://%s:3129/api", opts.GatewayHost)
		}

		svcOverride := map[string]any{
			"environment": env,
			"labels":      labels,
		}
		if opts.NetworkName != "" {
			if svcName == primaryService {
				svcOverride["networks"] = map[string]any{
					"slot_internal": map[string]any{
						"aliases": []string{"slot-" + opts.SlotID},
					},
				}
			} else {
				svcOverride["networks"] = []string{"slot_internal"}
			}
		}
		if opts.CPUs > 0 {
			svcOverride["cpus"] = opts.CPUs
		}
		if opts.MemoryBytes > 0 {
			svcOverride["mem_limit"] = fmt.Sprintf("%d", opts.MemoryBytes)
		}
		if opts.CgroupParent != "" {
			svcOverride["cgroup_parent"] = opts.CgroupParent
		}
		if svcName == primaryService && opts.WorkspaceVolume != "" {
			svcOverride["volumes"] = []string{
				fmt.Sprintf("%s:/workspaces", opts.WorkspaceVolume),
			}
			svcOverride["working_dir"] = workspaceFolder
		}
		services[svcName] = svcOverride
	}

	doc := map[string]any{
		"services": services,
	}

	if opts.NetworkName != "" {
		doc["networks"] = map[string]any{
			"slot_internal": map[string]any{
				"name":     opts.NetworkName,
				"external": true,
			},
		}
	}

	vols := map[string]any{}
	if opts.WorkspaceVolume != "" {
		vols[opts.WorkspaceVolume] = map[string]any{"external": true}
	}
	for _, dv := range opts.DataVolumes {
		if dv != "" {
			vols[dv] = map[string]any{
				"external": true,
				"name":     SlotDataVolumeName(opts.SlotID, dv),
			}
		}
	}
	if len(vols) > 0 {
		doc["volumes"] = vols
	}

	return yaml.Marshal(doc)
}

// SlotDataVolumeName returns the slot-scoped Docker volume name for a dataVolumes entry.
func SlotDataVolumeName(slotID, dv string) string {
	s := sanitizeDockerVolumePart(slotID)
	d := sanitizeDockerVolumePart(dv)
	if s == "" || d == "" {
		return ""
	}
	return "ado-data-" + s + "-" + d
}

func sanitizeDockerVolumePart(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "._-")
}

func injectProxyEnvInJSON(outConfig map[string]any, proxyURL, gatewayHost string) {
	noProxy := "localhost,127.0.0.1,::1"
	if gatewayHost != "" {
		noProxy += "," + gatewayHost
	}
	for _, envKey := range []string{"containerEnv", "remoteEnv"} {
		m, _ := outConfig[envKey].(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		m["NO_PROXY"] = noProxy
		m["no_proxy"] = noProxy
		if proxyURL != "" {
			m["HTTP_PROXY"] = proxyURL
			m["HTTPS_PROXY"] = proxyURL
			m["http_proxy"] = proxyURL
			m["https_proxy"] = proxyURL
		}
		if gatewayHost != "" {
			m["ADO_GITHUB_API_URL"] = fmt.Sprintf("http://%s:3129/api", gatewayHost)
		}
		outConfig[envKey] = m
	}
}

func injectRunArgsInJSON(outConfig map[string]any, opts contracts.ComposeGenOptions) {
	existing := toStringSlice(outConfig["runArgs"])
	args := make([]any, 0, len(existing)+7)
	for _, a := range existing {
		args = append(args, a)
	}
	if opts.NetworkName != "" {
		args = append(args, "--network="+opts.NetworkName, "--network-alias=slot-"+opts.SlotID)
	}
	if opts.CPUs > 0 {
		args = append(args, "--cpus="+strconv.FormatFloat(opts.CPUs, 'f', -1, 64))
	}
	if opts.MemoryBytes > 0 {
		args = append(args, fmt.Sprintf("--memory=%d", opts.MemoryBytes))
	}
	if opts.CgroupParent != "" {
		args = append(args, "--cgroup-parent="+opts.CgroupParent)
	}
	args = append(args, "--label=agent-devcontainer.slot="+opts.SlotID)
	if opts.InstanceID != "" {
		args = append(args, "--label=ado.instance="+opts.InstanceID)
	}
	if opts.Revision != "" {
		args = append(args, "--label=org.opencontainers.image.revision="+opts.Revision)
	}
	outConfig["runArgs"] = args
}