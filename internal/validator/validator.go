package validator

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var (
	tokenPrefixRe = regexp.MustCompile(`(?i)\b(ghp_[A-Za-z0-9_]{10,}|github_pat_[A-Za-z0-9_]{10,}|gho_[A-Za-z0-9_]{10,}|ghu_[A-Za-z0-9_]{10,}|ghs_[A-Za-z0-9_]{10,}|ghr_[A-Za-z0-9_]{10,}|xox[bp]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})\b`)
	pemHeaderRe   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	envVarRefRe   = regexp.MustCompile(`^\$\{[^}]+\}$`)
)

// Validator implements contracts.ConfigValidator for pre-CLI static and post-read security checks.
type Validator struct{}

// NewValidator constructs a new security config Validator.
func NewValidator() *Validator {
	return &Validator{}
}

// ValidateStatic inspects raw JSONC and YAML files BEFORE invoking devcontainer read-configuration.
func (v *Validator) ValidateStatic(_ context.Context, discovered *contracts.DiscoveredConfig) (*contracts.ValidationReport, error) {
	report := &contracts.ValidationReport{Valid: true}
	if discovered == nil {
		return report, nil
	}

	slotMemLimit := config.DefaultSlotMemoryBytes
	if discovered.Merged != nil && discovered.Merged.HostRequirements != nil && discovered.Merged.HostRequirements.MemoryBytes > 0 {
		slotMemLimit = discovered.Merged.HostRequirements.MemoryBytes
	}

	for _, src := range discovered.Sources {
		if src.IsYAML {
			v.validateComposeYAML(src, slotMemLimit, report)
		} else {
			v.validateJSONCSource(src, report)
		}
	}

	if strings.TrimSpace(discovered.ProjectRoot) != "" {
		dcDir := filepath.Join(discovered.ProjectRoot, ".devcontainer")
		if err := config.ValidateDevcontainerBuildPaths(dcDir, discovered.ProjectRoot); err != nil {
			addErrorAsIssue(report, err)
		}
		filteredFiles, err := config.ReadFilteredDevcontainerDir(discovered.ProjectRoot)
		if err != nil {
			addErrorAsIssue(report, err)
		} else {
			scanExtraDevcontainerFiles(filteredFiles, dcDir, report)
		}
	}

	report.Valid = len(report.Issues) == 0
	if !report.Valid {
		return report, reportToError(report)
	}
	return report, nil
}

// ValidateDevcontainerFiles validates devcontainer_files path/size/secret-filename constraints
// and scans file contents (including Dockerfiles and scripts) for embedded token prefixes and PEM private keys.
func (v *Validator) ValidateDevcontainerFiles(files map[string]string) error {
	sanitized, err := config.ValidateAndSanitizeDevcontainerFiles(files)
	if err != nil {
		return err
	}
	report := &contracts.ValidationReport{Valid: true}
	keys := make([]string, 0, len(sanitized))
	for k := range sanitized {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, rel := range keys {
		scanRawTextForTokensAndPEM(sanitized[rel], rel, report)
	}
	report.Valid = len(report.Issues) == 0
	if !report.Valid {
		return reportToError(report)
	}
	return nil
}

// ValidatePostRead validates the resolved DevcontainerConfig returned by devcontainer read-configuration.
func (v *Validator) ValidatePostRead(_ context.Context, merged *contracts.DevcontainerConfig, sourceLabel string) (*contracts.ValidationReport, error) {
	report := &contracts.ValidationReport{Valid: true}
	if merged == nil {
		return report, nil
	}
	if sourceLabel == "" {
		sourceLabel = "read-configuration"
	}

	if merged.InitializeCommand != nil {
		addIssue(report, sourceLabel, 0, "initializeCommand",
			"initializeCommand is forbidden because it runs on the devcontainer-orchestrator host",
			"Move setup commands into onCreateCommand or postCreateCommand inside the slot.")
	}
	if merged.Privileged != nil && *merged.Privileged {
		addIssue(report, sourceLabel, 0, "privileged",
			"privileged: true is forbidden in slot containers",
			"Remove privileged: true.")
	}
	if len(merged.CapAdd) > 0 {
		addIssue(report, sourceLabel, 0, "capAdd",
			fmt.Sprintf("capAdd (%v) is forbidden in slot containers", merged.CapAdd),
			"Remove capAdd.")
	}
	if len(merged.SecurityOpt) > 0 {
		addIssue(report, sourceLabel, 0, "securityOpt",
			fmt.Sprintf("securityOpt (%v) is forbidden in slot containers", merged.SecurityOpt),
			"Remove securityOpt.")
	}

	validateRunArgsSlice(merged.RunArgs, sourceLabel, 0, report)
	if merged.WorkspaceMount != "" {
		validateMountSpec(config.ParseMountSpec(merged.WorkspaceMount), sourceLabel, 0, "workspaceMount", report)
	}
	for _, m := range merged.Mounts {
		validateMountSpec(m, sourceLabel, 0, "mounts", report)
	}

	for k, val := range merged.ContainerEnv {
		validateSecretKV(k, val, sourceLabel, 0, "containerEnv."+k, report)
	}
	for k, val := range merged.RemoteEnv {
		validateSecretKV(k, val, sourceLabel, 0, "remoteEnv."+k, report)
	}

	report.Valid = len(report.Issues) == 0
	if !report.Valid {
		return report, reportToError(report)
	}
	return report, nil
}

func (v *Validator) validateJSONCSource(src contracts.ConfigSource, report *contracts.ValidationReport) {
	rawMap, err := config.ParseJSONCMap(src.RawBytes)
	if err != nil {
		addIssue(report, src.Path, 0, "", "invalid JSONC: "+err.Error(), "Fix JSONC syntax errors.")
		return
	}

	lineFor := func(key string) int {
		return config.FindJSONKeyLine(src.RawBytes, key)
	}

	// Rule 1: initializeCommand is always forbidden.
	if _, ok := rawMap["initializeCommand"]; ok {
		addIssue(report, src.Path, lineFor("initializeCommand"), "initializeCommand",
			"initializeCommand is forbidden because it executes on the devcontainer-orchestrator host",
			"Move setup steps into onCreateCommand or postCreateCommand.")
	}

	// Rule 2: devcontainer.json escapes.
	if priv, ok := rawMap["privileged"].(bool); ok && priv {
		addIssue(report, src.Path, lineFor("privileged"), "privileged",
			"privileged: true is forbidden",
			"Remove privileged: true.")
	}
	if caps, ok := rawMap["capAdd"].([]any); ok && len(caps) > 0 {
		addIssue(report, src.Path, lineFor("capAdd"), "capAdd",
			"capAdd is forbidden in slot containers",
			"Remove capAdd.")
	}
	if sec, ok := rawMap["securityOpt"].([]any); ok && len(sec) > 0 {
		addIssue(report, src.Path, lineFor("securityOpt"), "securityOpt",
			"securityOpt is forbidden in slot containers",
			"Remove securityOpt.")
	}
	if runArgsRaw, ok := rawMap["runArgs"].([]any); ok {
		args := make([]string, 0, len(runArgsRaw))
		for _, a := range runArgsRaw {
			if s, ok := a.(string); ok {
				args = append(args, s)
			}
		}
		validateRunArgsSlice(args, src.Path, lineFor("runArgs"), report)
	}
	if wsMount, ok := rawMap["workspaceMount"]; ok {
		ms := config.ParseMountSpec(wsMount)
		validateMountSpec(ms, src.Path, lineFor("workspaceMount"), "workspaceMount", report)
	}
	if mountsRaw, ok := rawMap["mounts"].([]any); ok {
		mountLine := lineFor("mounts")
		for _, item := range mountsRaw {
			ms := config.ParseMountSpec(item)
			validateMountSpec(ms, src.Path, mountLine, "mounts", report)
		}
	}

	// Rule 3: Inline JSON acquire local reference bans.
	if src.IsInline {
		if _, ok := rawMap["build"]; ok {
			addIssue(report, src.Path, lineFor("build"), "build",
				"inline devcontainer.json cannot reference local build.* paths",
				"Use a prebuilt image or features in inline mode.")
		}
		if _, ok := rawMap["dockerFile"]; ok {
			addIssue(report, src.Path, lineFor("dockerFile"), "dockerFile",
				"inline devcontainer.json cannot reference local dockerFile",
				"Use a prebuilt image in inline mode.")
		}
		if _, ok := rawMap["context"]; ok {
			addIssue(report, src.Path, lineFor("context"), "context",
				"inline devcontainer.json cannot reference local build context",
				"Use a prebuilt image in inline mode.")
		}
		if _, ok := rawMap["dockerComposeFile"]; ok {
			addIssue(report, src.Path, lineFor("dockerComposeFile"), "dockerComposeFile",
				"inline devcontainer.json cannot reference local dockerComposeFile",
				"Use a single-container image config in inline mode.")
		}
		if _, ok := rawMap["env_file"]; ok {
			addIssue(report, src.Path, lineFor("env_file"), "env_file",
				"inline devcontainer.json cannot reference local env_file",
				"Use containerEnv without plaintext secrets.")
		}
		scanInlineRelativeRefs(rawMap, "", src.Path, report)
	}

	// Rule 5: Plaintext secrets / docker.sock references in JSON tree.
	scanJSONForSecretsAndSockets(rawMap, "", src.Path, src.RawBytes, report)
}

func scanInlineRelativeRefs(v any, keyPath, file string, report *contracts.ValidationReport) {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			next := k
			if keyPath != "" {
				next = keyPath + "." + k
			}
			if hasInlineLocalPath(k) {
				addIssue(report, file, 0, next,
					fmt.Sprintf("inline devcontainer.json forbids relative local path key %q", k),
					"Remove local path references from inline JSON.")
			}
			scanInlineRelativeRefs(val, next, file, report)
		}
	case []any:
		for _, item := range tv {
			scanInlineRelativeRefs(item, keyPath, file, report)
		}
	case string:
		if hasInlineLocalPath(tv) {
			addIssue(report, file, 0, keyPath,
				fmt.Sprintf("inline devcontainer.json forbids relative local path %q", tv),
				"Remove local path references from inline JSON.")
		}
	}
}

func hasInlineLocalPath(s string) bool {
	if strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return true
	}
	if strings.Contains(s, "../") || strings.Contains(s, "=./") || strings.Contains(s, "/./") {
		return true
	}
	return false
}

func scanJSONForSecretsAndSockets(v any, keyPath, file string, raw []byte, report *contracts.ValidationReport) {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			next := k
			if keyPath != "" {
				next = keyPath + "." + k
			}
			if s, ok := val.(string); ok {
				ln := config.FindJSONKeyLine(raw, k)
				validateSecretKV(k, s, file, ln, next, report)
				if strings.Contains(strings.ToLower(s), "docker.sock") {
					addIssue(report, file, ln, next,
						"docker.sock access is forbidden in slot configurations",
						"Remove any /var/run/docker.sock reference.")
				}
			} else {
				scanJSONForSecretsAndSockets(val, next, file, raw, report)
			}
		}
	case []any:
		for _, item := range tv {
			scanJSONForSecretsAndSockets(item, keyPath, file, raw, report)
		}
	case string:
		validateSecretKV("", tv, file, 0, keyPath, report)
		if strings.Contains(strings.ToLower(tv), "docker.sock") {
			addIssue(report, file, 0, keyPath,
				"docker.sock access is forbidden in slot configurations",
				"Remove any /var/run/docker.sock reference.")
		}
	}
}

func validateRunArgsSlice(args []string, file string, line int, report *contracts.ValidationReport) {
	forbiddenExact := map[string]string{
		"--privileged":   "privileged execution is forbidden",
		"--volumes-from": "volumes-from is forbidden in runArgs",
		"-v":             "bind mounts (-v) are forbidden in runArgs",
		"--volume":       "bind mounts (--volume) are forbidden in runArgs",
		"--mount":        "custom mounts (--mount) are forbidden in runArgs",
		"--cap-add":      "cap-add is forbidden in runArgs",
		"--security-opt": "security-opt is forbidden in runArgs",
		"--device":       "host devices are forbidden in runArgs",
		"--net":          "network flags are forbidden in runArgs",
		"--network":      "network flags are forbidden in runArgs",
		"--pid":          "PID namespace sharing is forbidden in runArgs",
		"--ipc":          "IPC namespace sharing is forbidden in runArgs",
		"--uts":          "UTS namespace sharing is forbidden in runArgs",
		"--userns":       "user namespace sharing is forbidden in runArgs",
		"--cgroupns":     "cgroup namespace sharing is forbidden in runArgs",
	}
	forbiddenPrefix := []string{
		"--privileged=",
		"--volumes-from=",
		"--volume=",
		"--mount=",
		"--cap-add=",
		"--security-opt=",
		"--device=",
	}
	namespacePrefix := []string{
		"--net=",
		"--network=",
		"--pid=",
		"--ipc=",
		"--uts=",
		"--userns=",
		"--cgroupns=",
	}

	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		lower := strings.ToLower(arg)

		// Catch attached/glued short -v flags (-v/:/mnt, -v=/:/mnt, -v).
		if lower == "-v" || strings.HasPrefix(lower, "-v") {
			addIssue(report, file, line, "runArgs",
				fmt.Sprintf("runArgs %q: bind mounts (-v) are forbidden in runArgs", arg),
				"Use named Docker volumes in mounts instead of runArgs -v.")
			continue
		}

		if msg, ok := forbiddenExact[lower]; ok {
			if isNamespaceFlag(lower) && i+1 < len(args) {
				val := strings.ToLower(strings.TrimSpace(args[i+1]))
				if isAllowedNamespaceValue(lower, val) {
					i++
					continue
				}
				addIssue(report, file, line, "runArgs",
					fmt.Sprintf("runArgs %q %q is forbidden", arg, args[i+1]),
					"Remove host or container namespace sharing flags from runArgs.")
				i++
				continue
			}
			addIssue(report, file, line, "runArgs",
				fmt.Sprintf("runArgs %q: %s", arg, msg),
				"Remove privileged, host namespace, device, or mount flags from runArgs.")
			continue
		}

		matched := false
		for _, pref := range forbiddenPrefix {
			if strings.HasPrefix(lower, pref) {
				addIssue(report, file, line, "runArgs",
					fmt.Sprintf("runArgs %q is forbidden", arg),
					"Remove host escape flags from runArgs.")
				matched = true
				break
			}
		}
		if matched {
			continue
		}

		for _, pref := range namespacePrefix {
			if strings.HasPrefix(lower, pref) {
				val := strings.TrimPrefix(lower, pref)
				flagName := strings.TrimSuffix(pref, "=")
				if !isAllowedNamespaceValue(flagName, val) {
					addIssue(report, file, line, "runArgs",
						fmt.Sprintf("runArgs %q is forbidden", arg),
						"Remove host or container namespace sharing flags from runArgs.")
				}
				matched = true
				break
			}
		}
		if matched {
			continue
		}

		if strings.Contains(lower, "docker.sock") {
			addIssue(report, file, line, "runArgs",
				"docker.sock mount in runArgs is forbidden",
				"Remove docker.sock references.")
		}
	}
}

func isNamespaceFlag(flag string) bool {
	switch flag {
	case "--net", "--network", "--pid", "--ipc", "--uts", "--userns", "--cgroupns":
		return true
	default:
		return false
	}
}

func isAllowedNamespaceValue(flag, val string) bool {
	switch flag {
	case "--net", "--network":
		return val == "none"
	case "--pid", "--ipc", "--uts", "--userns", "--cgroupns":
		return val == "private" || val == "none"
	default:
		return false
	}
}

func validateMountSpec(m contracts.MountSpec, file string, line int, keyPath string, report *contracts.ValidationReport) {
	if strings.Contains(strings.ToLower(m.Source), "docker.sock") || strings.Contains(strings.ToLower(m.Raw), "docker.sock") {
		addIssue(report, file, line, keyPath,
			"docker.sock mount is forbidden",
			"Remove docker.sock from mounts.")
		return
	}
	if m.Type == "bind" {
		addIssue(report, file, line, keyPath,
			fmt.Sprintf("host bind mount %q is forbidden", m.Source),
			"Use named Docker volumes (type=volume) instead of bind mounts.")
		return
	}
	if m.Type != "volume" && m.Type != "tmpfs" {
		if looksLikeHostPath(m.Source) {
			addIssue(report, file, line, keyPath,
				fmt.Sprintf("host path mount %q is forbidden", m.Source),
				"Use type=volume with a named Docker volume.")
		}
	} else if m.Type == "volume" && looksLikeHostPath(m.Source) {
		addIssue(report, file, line, keyPath,
			fmt.Sprintf("volume source %q must be a named volume, not a host path", m.Source),
			"Set source to a named volume identifier without slashes.")
	}
}

func (v *Validator) validateComposeYAML(src contracts.ConfigSource, slotMemLimit int64, report *contracts.ValidationReport) {
	var root yaml.Node
	if err := yaml.Unmarshal(src.RawBytes, &root); err != nil {
		addIssue(report, src.Path, 0, "", "invalid YAML: "+err.Error(), "Fix YAML syntax errors.")
		return
	}
	if len(root.Content) == 0 {
		return
	}
	doc, err := expandYAMLNode(root.Content[0], map[*yaml.Node]bool{}, 0)
	if err != nil {
		addIssue(report, src.Path, 0, "", err.Error(), "Remove cyclic YAML aliases.")
		return
	}
	if doc == nil || doc.Kind != yaml.MappingNode {
		return
	}

	scanYAMLSecretsAndSockets(doc, "", src.Path, report)

	// Reject non-internal user-defined networks.
	if netsNode := findMappingValue(doc, "networks"); netsNode != nil && netsNode.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(netsNode.Content); i += 2 {
			netKeyNode := netsNode.Content[i]
			netName := netKeyNode.Value
			netVal := netsNode.Content[i+1]

			extNode := findMappingValue(netVal, "external")
			intNode := findMappingValue(netVal, "internal")
			drvNode := findMappingValue(netVal, "driver")

			isExternal := extNode != nil && strings.EqualFold(strings.TrimSpace(extNode.Value), "true")
			isInternal := intNode != nil && strings.EqualFold(strings.TrimSpace(intNode.Value), "true")
			driverVal := ""
			if drvNode != nil {
				driverVal = strings.ToLower(strings.TrimSpace(drvNode.Value))
			}

			if isExternal || !isInternal || driverVal == "host" || driverVal == "macvlan" || driverVal == "ipvlan" {
				addIssue(report, src.Path, netKeyNode.Line, "networks."+netName,
					fmt.Sprintf("non-internal or external network %q is forbidden in slot compose files", netName),
					"Remove custom external/bridge networks; the orchestrator attaches an isolated internal: true network.")
			}
		}
	}

	if volsNode := findMappingValue(doc, "volumes"); volsNode != nil && volsNode.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(volsNode.Content); i += 2 {
			volName := volsNode.Content[i].Value
			volVal := volsNode.Content[i+1]
			if driverOpts := findMappingValue(volVal, "driver_opts"); driverOpts != nil && driverOpts.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(driverOpts.Content); j += 2 {
					k := strings.ToLower(driverOpts.Content[j].Value)
					val := strings.ToLower(driverOpts.Content[j+1].Value)
					if (k == "o" && strings.Contains(val, "bind")) ||
						(k == "type" && val == "none") ||
						(k == "device" && looksLikeHostPath(driverOpts.Content[j+1].Value)) {
						addIssue(report, src.Path, driverOpts.Content[j].Line,
							fmt.Sprintf("volumes.%s.driver_opts.%s", volName, driverOpts.Content[j].Value),
							"bind-backed driver_opts volume is forbidden",
							"Use standard named Docker volumes without host bind driver_opts.")
					}
				}
			}
		}
	}

	for _, topKey := range []string{"secrets", "configs"} {
		if secNode := findMappingValue(doc, topKey); secNode != nil && secNode.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(secNode.Content); i += 2 {
				itemName := secNode.Content[i].Value
				itemVal := secNode.Content[i+1]
				if fileNode := findMappingValue(itemVal, "file"); fileNode != nil {
					addIssue(report, src.Path, fileNode.Line,
						fmt.Sprintf("%s.%s.file", topKey, itemName),
						fmt.Sprintf("host file %s (%q) is forbidden in slot compose files", topKey, fileNode.Value),
						"Remove host file secrets/configs from compose.")
				}
			}
		}
	}

	svcsNode := findMappingValue(doc, "services")
	if svcsNode == nil || svcsNode.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(svcsNode.Content); i += 2 {
		svcName := svcsNode.Content[i].Value
		svcNode := svcsNode.Content[i+1]
		if svcNode.Kind != yaml.MappingNode {
			continue
		}
		v.validateComposeService(src.Path, svcName, svcNode, slotMemLimit, report)
	}
}

// expandYAMLNode resolves YAML aliases and YAML merge keys (<<: *alias or <<: [*a, *b])
// while guarding against cyclic aliases and preserving source line numbers.
func expandYAMLNode(node *yaml.Node, active map[*yaml.Node]bool, depth int) (*yaml.Node, error) {
	if node == nil {
		return nil, nil
	}
	if depth > 64 {
		return nil, fmt.Errorf("YAML alias nesting exceeds maximum depth")
	}

	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return node, nil
		}
		if active[node.Alias] {
			return nil, fmt.Errorf("cyclic YAML alias detected at line %d", node.Line)
		}
		active[node.Alias] = true
		defer delete(active, node.Alias)
		return expandYAMLNode(node.Alias, active, depth+1)
	}

	switch node.Kind {
	case yaml.DocumentNode:
		cp := *node
		cp.Content = make([]*yaml.Node, 0, len(node.Content))
		for _, child := range node.Content {
			ec, err := expandYAMLNode(child, active, depth+1)
			if err != nil {
				return nil, err
			}
			cp.Content = append(cp.Content, ec)
		}
		return &cp, nil

	case yaml.SequenceNode:
		cp := *node
		cp.Content = make([]*yaml.Node, 0, len(node.Content))
		for _, child := range node.Content {
			ec, err := expandYAMLNode(child, active, depth+1)
			if err != nil {
				return nil, err
			}
			cp.Content = append(cp.Content, ec)
		}
		return &cp, nil

	case yaml.MappingNode:
		type kvPair struct {
			k *yaml.Node
			v *yaml.Node
		}
		explicit := make([]kvPair, 0, len(node.Content)/2)
		explicitKeys := make(map[string]bool, len(node.Content)/2)
		var mergeSources []*yaml.Node

		for i := 0; i+1 < len(node.Content); i += 2 {
			kNode := node.Content[i]
			vNode := node.Content[i+1]
			if kNode.Value == "<<" {
				expV, err := expandYAMLNode(vNode, active, depth+1)
				if err != nil {
					return nil, err
				}
				switch expV.Kind {
				case yaml.MappingNode:
					mergeSources = append(mergeSources, expV)
				case yaml.SequenceNode:
					for _, item := range expV.Content {
						if item != nil && item.Kind == yaml.MappingNode {
							mergeSources = append(mergeSources, item)
						}
					}
				}
				continue
			}

			expV, err := expandYAMLNode(vNode, active, depth+1)
			if err != nil {
				return nil, err
			}
			explicitKeys[kNode.Value] = true
			explicit = append(explicit, kvPair{k: kNode, v: expV})
		}

		merged := make([]*yaml.Node, 0, len(node.Content))
		seen := make(map[string]bool, len(explicitKeys))
		for _, p := range explicit {
			seen[p.k.Value] = true
			merged = append(merged, p.k, p.v)
		}
		for _, srcMap := range mergeSources {
			for i := 0; i+1 < len(srcMap.Content); i += 2 {
				mk := srcMap.Content[i]
				mv := srcMap.Content[i+1]
				if seen[mk.Value] {
					continue
				}
				seen[mk.Value] = true
				merged = append(merged, mk, mv)
			}
		}

		cp := *node
		cp.Content = merged
		return &cp, nil

	default:
		return node, nil
	}
}

func (v *Validator) validateComposeService(file, svcName string, svc *yaml.Node, slotMemLimit int64, report *contracts.ValidationReport) {
	prefix := "services." + svcName + "."

	for i := 0; i+1 < len(svc.Content); i += 2 {
		kNode := svc.Content[i]
		vNode := svc.Content[i+1]
		key := kNode.Value

		switch key {
		case "privileged":
			if strings.EqualFold(vNode.Value, "true") {
				addIssue(report, file, kNode.Line, prefix+key,
					"privileged: true is forbidden",
					"Remove privileged: true.")
			}
		case "network_mode":
			low := strings.ToLower(strings.TrimSpace(vNode.Value))
			if low != "none" {
				addIssue(report, file, kNode.Line, prefix+key,
					fmt.Sprintf("network_mode %q is forbidden", vNode.Value),
					"Let the orchestrator attach the isolated internal: true slot network.")
			}
		case "pid", "ipc", "userns_mode", "cgroup", "uts":
			low := strings.ToLower(strings.TrimSpace(vNode.Value))
			if low != "private" && low != "none" {
				addIssue(report, file, kNode.Line, prefix+key,
					fmt.Sprintf("%s: %s is forbidden", key, vNode.Value),
					fmt.Sprintf("Remove %s: %s.", key, vNode.Value))
			}
		case "volumes_from":
			addIssue(report, file, kNode.Line, prefix+key,
				"volumes_from is forbidden in slot compose files",
				"Use explicit named Docker volumes instead.")
		case "env_file":
			addIssue(report, file, kNode.Line, prefix+key,
				"env_file is forbidden in slot compose files because it reads host files",
				"Define non-secret defaults in containerEnv or create .env inside the slot.")
		case "extends":
			addIssue(report, file, kNode.Line, prefix+key,
				"extends is forbidden in slot compose files",
				"Inline service settings inside compose files within the project.")
		case "devices":
			addIssue(report, file, kNode.Line, prefix+key,
				"host devices mapping is forbidden",
				"Remove devices from the compose service.")
		case "cap_add":
			addIssue(report, file, kNode.Line, prefix+key,
				"cap_add is forbidden in slot compose files",
				"Remove cap_add.")
		case "security_opt":
			if vNode.Kind == yaml.SequenceNode {
				for _, item := range vNode.Content {
					if strings.Contains(strings.ToLower(item.Value), "unconfined") {
						addIssue(report, file, item.Line, prefix+key,
							fmt.Sprintf("security_opt %q is forbidden", item.Value),
							"Remove unconfined security_opt entries.")
					}
				}
			}
		case "build":
			if addCtx := findMappingValue(vNode, "additional_contexts"); addCtx != nil {
				addIssue(report, file, addCtx.Line, prefix+"build.additional_contexts",
					"build.additional_contexts is forbidden in slot compose files",
					"Remove build.additional_contexts.")
			}
		case "volumes":
			validateComposeVolumes(file, prefix+"volumes", vNode, report)
		case "shm_size":
			shmBytes, err := config.ParseMemoryBytes(vNode.Value)
			if err != nil {
				addIssue(report, file, vNode.Line, prefix+"shm_size",
					fmt.Sprintf("invalid shm_size %q: %v", vNode.Value, err),
					"Specify a valid size such as \"512mb\" or \"1gb\".")
			} else if shmBytes > slotMemLimit {
				addIssue(report, file, vNode.Line, prefix+"shm_size",
					fmt.Sprintf("shm_size %q (%d bytes) exceeds slot hostRequirements.memory (%d bytes)", vNode.Value, shmBytes, slotMemLimit),
					"Reduce shm_size or increase hostRequirements.memory.")
			}
		}
	}
}

func validateComposeVolumes(file, keyPath string, vNode *yaml.Node, report *contracts.ValidationReport) {
	if vNode.Kind != yaml.SequenceNode {
		return
	}
	for _, item := range vNode.Content {
		switch item.Kind {
		case yaml.ScalarNode:
			raw := strings.TrimSpace(item.Value)
			if strings.Contains(strings.ToLower(raw), "docker.sock") {
				addIssue(report, file, item.Line, keyPath,
					"docker.sock bind mount is forbidden",
					"Remove docker.sock volume mount.")
				continue
			}
			parts := strings.Split(raw, ":")
			if len(parts) >= 2 {
				src := strings.TrimSpace(parts[0])
				if looksLikeHostPath(src) || strings.HasPrefix(src, "$") {
					addIssue(report, file, item.Line, keyPath,
						fmt.Sprintf("host bind mount %q is forbidden", raw),
						"Use a named Docker volume (e.g. \"cache-vol:/path\").")
				}
			}
		case yaml.MappingNode:
			typeNode := findMappingValue(item, "type")
			srcNode := findMappingValue(item, "source")
			volType := ""
			if typeNode != nil {
				volType = strings.ToLower(strings.TrimSpace(typeNode.Value))
			}
			srcVal := ""
			if srcNode != nil {
				srcVal = strings.TrimSpace(srcNode.Value)
			}
			if strings.Contains(strings.ToLower(srcVal), "docker.sock") {
				addIssue(report, file, item.Line, keyPath,
					"docker.sock volume mount is forbidden",
					"Remove docker.sock mount.")
				continue
			}
			if volType == "bind" || (volType != "volume" && volType != "tmpfs" && looksLikeHostPath(srcVal)) || (volType == "volume" && looksLikeHostPath(srcVal)) {
				addIssue(report, file, item.Line, keyPath,
					fmt.Sprintf("host bind mount (type=%q, source=%q) is forbidden", volType, srcVal),
					"Use type: volume with a named Docker volume.")
			}
		}
	}
}

func scanYAMLSecretsAndSockets(node *yaml.Node, keyPath, file string, report *contracts.ValidationReport) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, c := range node.Content {
			scanYAMLSecretsAndSockets(c, keyPath, file, report)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i].Value
			v := node.Content[i+1]
			next := k
			if keyPath != "" {
				next = keyPath + "." + k
			}
			if v.Kind == yaml.ScalarNode {
				validateSecretKV(k, v.Value, file, v.Line, next, report)
				if strings.Contains(strings.ToLower(v.Value), "docker.sock") {
					addIssue(report, file, v.Line, next,
						"docker.sock access is forbidden in slot compose files",
						"Remove docker.sock references.")
				}
			} else {
				scanYAMLSecretsAndSockets(v, next, file, report)
			}
		}
	case yaml.SequenceNode:
		for _, c := range node.Content {
			scanYAMLSecretsAndSockets(c, keyPath, file, report)
		}
	case yaml.ScalarNode:
		validateSecretKV("", node.Value, file, node.Line, keyPath, report)
	}
}

func validateSecretKV(key, val, file string, line int, keyPath string, report *contracts.ValidationReport) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return
	}
	if pemHeaderRe.MatchString(trimmed) {
		addIssue(report, file, line, keyPath,
			"plaintext private key material is forbidden in config files",
			"Unlock private keys in daemon RAM with auth-unlock or reference a 0600 file in .devcontainer/agent-devcontainer/profile.json.")
		return
	}
	if tokenPrefixRe.MatchString(trimmed) {
		addIssue(report, file, line, keyPath,
			"plaintext token literal is forbidden in config files",
			"Unlock tokens in daemon RAM with auth-unlock or reference a 0600 file in .devcontainer/agent-devcontainer/profile.json.")
		return
	}

	upperKey := strings.ToUpper(key)
	isSensitiveKey := strings.Contains(upperKey, "TOKEN") ||
		strings.Contains(upperKey, "SECRET") ||
		strings.Contains(upperKey, "PASSWORD") ||
		strings.Contains(upperKey, "PASSWD") ||
		strings.Contains(upperKey, "API_KEY") ||
		strings.Contains(upperKey, "PRIVATE_KEY") ||
		strings.Contains(upperKey, "ACCESS_KEY")

	if isSensitiveKey && len(trimmed) >= 20 && !envVarRefRe.MatchString(trimmed) && !strings.Contains(trimmed, "${") {
		addIssue(report, file, line, keyPath,
			fmt.Sprintf("plaintext secret value under key %q is forbidden", key),
			"Reference an environment variable (${VAR}) or configure credentials via .devcontainer/agent-devcontainer/profile.json.")
	}
}

func findMappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func looksLikeHostPath(p string) bool {
	s := strings.TrimSpace(p)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "~") {
		return true
	}
	if strings.Contains(s, "${localWorkspaceFolder}") || strings.Contains(s, "${localEnv:") {
		return true
	}
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return true
	}
	return false
}

func scanExtraDevcontainerFiles(files map[string]string, dcDir string, report *contracts.ValidationReport) {
	if len(files) == 0 {
		return
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, rel := range keys {
		if isStructuredConfigExt(rel) {
			continue
		}
		filePath := rel
		if dcDir != "" {
			filePath = filepath.Join(dcDir, filepath.FromSlash(rel))
		}
		scanRawTextForTokensAndPEM(files[rel], filePath, report)
	}
}

func isStructuredConfigExt(rel string) bool {
	ext := strings.ToLower(path.Ext(rel))
	return ext == ".json" || ext == ".jsonc" || ext == ".yml" || ext == ".yaml"
}

func scanRawTextForTokensAndPEM(content, filePath string, report *contracts.ValidationReport) {
	lines := strings.Split(content, "\n")
	for idx, line := range lines {
		if pemHeaderRe.MatchString(line) {
			addIssue(report, filePath, idx+1, "",
				"plaintext private key material is forbidden in devcontainer files",
				"Remove private keys from .devcontainer files; configure credentials via auth-unlock and .devcontainer/agent-devcontainer/profile.json.")
		}
		if tokenPrefixRe.MatchString(line) {
			addIssue(report, filePath, idx+1, "",
				"plaintext token literal is forbidden in devcontainer files",
				"Remove plaintext tokens from .devcontainer files; configure credentials via auth-unlock and .devcontainer/agent-devcontainer/profile.json.")
		}
	}
}

func addErrorAsIssue(report *contracts.ValidationReport, err error) {
	if err == nil {
		return
	}
	if ee, ok := contracts.AsEngineError(err); ok {
		report.Issues = append(report.Issues, contracts.ValidationIssue{
			Code:     ee.Code,
			Severity: "error",
			File:     ee.File,
			Line:     ee.Line,
			Key:      ee.Key,
			Message:  ee.Message,
			Hint:     ee.Hint,
		})
		return
	}
	addIssue(report, "", 0, "", err.Error(), "")
}

func addIssue(report *contracts.ValidationReport, file string, line int, key, msg, hint string) {
	report.Issues = append(report.Issues, contracts.ValidationIssue{
		Code:     contracts.ErrConfigValidation,
		Severity: "error",
		File:     file,
		Line:     line,
		Key:      key,
		Message:  msg,
		Hint:     hint,
	})
}

func reportToError(report *contracts.ValidationReport) error {
	if len(report.Issues) == 0 {
		return nil
	}
	first := report.Issues[0]
	code := first.Code
	if code == "" {
		code = contracts.ErrConfigValidation
	}
	msg := fmt.Sprintf("configuration failed security validation (%d issue(s)): %s", len(report.Issues), first.Message)
	return contracts.NewError(code, msg).
		WithLocation(first.File, first.Line, first.Key).
		WithHint(first.Hint)
}
