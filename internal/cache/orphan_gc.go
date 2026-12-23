package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	orphanInspectChunkSize = 64
	slotLabelKey           = "agent-devcontainer.slot"
	instanceLabelKey       = "ado.instance"
)

var patternASlotImageRe = regexp.MustCompile(`^vsc-(slot-[a-z0-9-]+)-[0-9a-f]{12,}(?:-(?:features|uid)){0,2}$`)

type dockerImageLSRow struct {
	ID, Repository, Tag, Digest, CreatedAt string
}

type dockerImageInspectRow struct {
	ID          string                             `json:"Id"`
	RepoTags    []string                           `json:"RepoTags"`
	RepoDigests []string                           `json:"RepoDigests"`
	Created     string                             `json:"Created"`
	Config      struct{ Labels map[string]string } `json:"Config"`
}

type dockerVolumeLSRow struct{ Name, Labels string }

type dockerVolumeInspectRow struct {
	Name, CreatedAt string
	Labels          map[string]string
}

type dockerContainerInspectRow struct {
	ID     string `json:"Id"`
	Image  string `json:"Image"`
	Config struct {
		Image  string
		Labels map[string]string
	} `json:"Config"`
	Mounts []struct{ Type, Name string } `json:"Mounts"`
}

type imageCandidate struct {
	id, repository, tag, ref, slotID string
	patternB                         bool
}

func (m *Manager) runDockerCmd(ctx context.Context, args ...string) (string, string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, m.cfg.DockerCmdTimeout)
	defer cancel()
	return m.cfg.Runner.Run(cmdCtx, m.cfg.DockerBin, args...)
}

func inspectChunked[T any](ctx context.Context, m *Manager, baseArgs, targets []string, label string) ([]T, error) {
	var rows []T
	for start := 0; start < len(targets); start += orphanInspectChunkSize {
		args := append(append([]string(nil), baseArgs...), targets[start:min(start+orphanInspectChunkSize, len(targets))]...)
		out, stderr, err := m.runDockerCmd(ctx, args...)
		if err != nil && !isOnlyNotFoundStderr(stderr) {
			return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("%s (%s)", label, strings.TrimSpace(stderr)), err)
		}
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			var row T
			if json.Unmarshal([]byte(line), &row) == nil {
				rows = append(rows, row)
			}
		}
	}
	return rows, nil
}

func (m *Manager) runOrphanGC(ctx context.Context, instID string, knownVolumes map[string]struct{}, provider ProtectedSlotsProvider) (int, int, error) {
	if m.cfg.Runner == nil {
		return 0, 0, nil
	}
	// TOCTOU-safe scan order: run all Docker discovery and inspect calls BEFORE provider(ctx).
	imgCandidates, imgLSErr := m.listOrphanImageCandidates(ctx)
	volCandidates, volLSErr := m.listOrphanVolumeCandidates(ctx, knownVolumes)
	inUseImages, mountedVolumes, psErr := m.scanContainers(ctx)

	var inspectedImgs []dockerImageInspectRow
	var imgInspErr error
	if imgLSErr == nil && psErr == nil && len(imgCandidates) > 0 {
		ids, seen := make([]string, 0, len(imgCandidates)), make(map[string]struct{}, len(imgCandidates))
		for _, c := range imgCandidates {
			if _, ok := seen[c.id]; !ok {
				seen[c.id], ids = struct{}{}, append(ids, c.id)
			}
		}
		inspectedImgs, imgInspErr = inspectChunked[dockerImageInspectRow](ctx, m, []string{"image", "inspect", "--format", "{{json .}}"}, ids, "docker image inspect")
	}

	var inspectedVols []dockerVolumeInspectRow
	var volInspErr error
	if volLSErr == nil && psErr == nil && len(volCandidates) > 0 {
		inspectedVols, volInspErr = inspectChunked[dockerVolumeInspectRow](ctx, m, []string{"volume", "inspect", "--format", "{{json .}}"}, volCandidates, "docker volume inspect")
	}

	errs := make([]error, 0, 5)
	for _, e := range []error{imgLSErr, volLSErr, psErr, imgInspErr, volInspErr} {
		if e != nil {
			errs = append(errs, e)
		}
	}

	protectedSlots, provErr := provider(ctx)
	if provErr != nil {
		errs = append(errs, contracts.WrapError(contracts.ErrInternal, "protected slots provider failed", provErr))
		return 0, 0, errors.Join(errs...)
	}
	if protectedSlots == nil {
		protectedSlots = map[string]struct{}{}
	}

	now, grace := m.now(), m.cfg.OrphanGraceWindow
	var imagesRemoved, volumesRemoved int

	if imgLSErr == nil && psErr == nil && imgInspErr == nil {
		infoByID := make(map[string]dockerImageInspectRow, len(inspectedImgs))
		for _, info := range inspectedImgs {
			if info.ID != "" {
				infoByID[info.ID] = info
			}
		}
		for _, cand := range imgCandidates {
			info, ok := infoByID[cand.id]
			if !ok || len(info.RepoDigests) > 0 {
				continue
			}
			if inst := strings.TrimSpace(info.Config.Labels[instanceLabelKey]); inst != "" && inst != instID {
				continue
			}
			if created, ok := parseDockerTimestamp(info.Created); !ok || now.Sub(created) < grace {
				continue
			}
			if isImageReferenced(cand, info, inUseImages) || isImageProtected(cand, protectedSlots) {
				continue
			}
			if _, stderr, rmErr := m.runDockerCmd(ctx, "image", "rm", cand.ref); rmErr != nil {
				if !isNotFoundOutput(stderr) {
					errs = append(errs, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker image rm %q (%s)", cand.ref, strings.TrimSpace(stderr)), rmErr))
				}
				continue
			}
			imagesRemoved++
		}
	}

	if volLSErr == nil && psErr == nil && volInspErr == nil {
		infoByName := make(map[string]dockerVolumeInspectRow, len(inspectedVols))
		for _, info := range inspectedVols {
			if info.Name != "" {
				infoByName[info.Name] = info
			}
		}
		for _, name := range volCandidates {
			info, ok := infoByName[name]
			if _, isKnown := knownVolumes[name]; isKnown || !ok {
				continue
			}
			if inst := strings.TrimSpace(info.Labels[instanceLabelKey]); inst != "" && inst != instID {
				continue
			}
			if created, ok := parseDockerTimestamp(info.CreatedAt); !ok || now.Sub(created) < grace {
				continue
			}
			if _, mounted := mountedVolumes[name]; mounted || isVolumeProtected(name, info.Labels, protectedSlots) {
				continue
			}
			if _, stderr, rmErr := m.runDockerCmd(ctx, "volume", "rm", name); rmErr != nil {
				if !isNotFoundOutput(stderr) {
					errs = append(errs, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker volume rm %q (%s)", name, strings.TrimSpace(stderr)), rmErr))
				}
				continue
			}
			volumesRemoved++
		}
	}
	return imagesRemoved, volumesRemoved, errors.Join(errs...)
}

func (m *Manager) listOrphanImageCandidates(ctx context.Context) ([]imageCandidate, error) {
	out, stderr, err := m.runDockerCmd(ctx, "image", "ls", "--no-trunc", "--digests", "--format", "{{json .}}")
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker image ls (%s)", strings.TrimSpace(stderr)), err)
	}
	var candidates []imageCandidate
	for _, line := range strings.Split(out, "\n") {
		var row dockerImageLSRow
		if line = strings.TrimSpace(line); line == "" || json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		repo, tag, digest := strings.TrimSpace(row.Repository), strings.TrimSpace(row.Tag), strings.TrimSpace(row.Digest)
		if repo == "" || repo == "<none>" || tag == "" || tag == "<none>" || strings.Contains(repo, "/") || digest != "<none>" {
			continue
		}
		ref := repo + ":" + tag
		if ref == m.cfg.EngineImage || repo == m.cfg.EngineImage {
			continue
		}
		if matches := patternASlotImageRe.FindStringSubmatch(repo); len(matches) == 2 {
			candidates = append(candidates, imageCandidate{id: row.ID, repository: repo, tag: tag, ref: ref, slotID: matches[1]})
		} else if strings.HasPrefix(repo, "0-slot-") {
			candidates = append(candidates, imageCandidate{id: row.ID, repository: repo, tag: tag, ref: ref, patternB: true})
		}
	}
	return candidates, nil
}

func (m *Manager) listOrphanVolumeCandidates(ctx context.Context, knownVolumes map[string]struct{}) ([]string, error) {
	out, stderr, err := m.runDockerCmd(ctx, "volume", "ls", "--format", "{{json .}}")
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker volume ls (%s)", strings.TrimSpace(stderr)), err)
	}
	var candidates []string
	seen := make(map[string]struct{})
	for _, line := range strings.Split(out, "\n") {
		var row dockerVolumeLSRow
		if line = strings.TrimSpace(line); line == "" || json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		name := strings.TrimSpace(row.Name)
		if _, isKnown := knownVolumes[name]; name == "" || isKnown {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		if _, hasSlot := parseDockerCSVLabels(row.Labels)[slotLabelKey]; hasSlot || strings.HasPrefix(name, "ado-ws-slot-") || strings.HasPrefix(name, "ado-data-slot-") {
			seen[name], candidates = struct{}{}, append(candidates, name)
		}
	}
	return candidates, nil
}

func (m *Manager) scanContainers(ctx context.Context) (map[string]struct{}, map[string]struct{}, error) {
	inUseImages, mountedVolumes := make(map[string]struct{}), make(map[string]struct{})
	out, stderr, err := m.runDockerCmd(ctx, "ps", "-a", "-q", "--no-trunc")
	if err != nil {
		return nil, nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker ps -a (%s)", strings.TrimSpace(stderr)), err)
	}
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return inUseImages, mountedVolumes, nil
	}
	rows, err := inspectChunked[dockerContainerInspectRow](ctx, m, []string{"inspect", "--format", "{{json .}}"}, ids, "docker inspect containers")
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		if row.Image != "" {
			inUseImages[row.Image] = struct{}{}
		}
		if row.Config.Image != "" {
			inUseImages[row.Config.Image] = struct{}{}
		}
		for _, mnt := range row.Mounts {
			if mnt.Name != "" && (mnt.Type == "" || strings.EqualFold(mnt.Type, "volume")) {
				mountedVolumes[mnt.Name] = struct{}{}
			}
		}
	}
	return inUseImages, mountedVolumes, nil
}

func isImageReferenced(cand imageCandidate, info dockerImageInspectRow, inUse map[string]struct{}) bool {
	for _, k := range append([]string{cand.id, cand.ref}, info.RepoTags...) {
		if _, ok := inUse[k]; ok {
			return true
		}
	}
	return false
}

func isImageProtected(cand imageCandidate, protected map[string]struct{}) bool {
	if cand.slotID != "" {
		_, ok := protected[cand.slotID]
		return ok
	}
	for sid := range protected {
		if cand.patternB && strings.HasPrefix(cand.repository, "0-"+sid+"-") {
			return true
		}
	}
	return false
}

func isVolumeProtected(name string, labels map[string]string, protected map[string]struct{}) bool {
	if slot := strings.TrimSpace(labels[slotLabelKey]); slot != "" {
		if _, ok := protected[slot]; ok {
			return true
		}
	}
	for sid := range protected {
		ws, data := "ado-ws-"+sid, "ado-data-"+sid
		if name == ws || strings.HasPrefix(name, ws+"-") || name == data || strings.HasPrefix(name, data+"-") {
			return true
		}
	}
	return false
}

func parseDockerCSVLabels(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		if k, v, ok := strings.Cut(part, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		} else {
			out[part] = ""
		}
	}
	return out
}

func parseDockerTimestamp(raw string) (time.Time, bool) {
	if s := strings.TrimSpace(raw); s != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05 -0700 MST", "2006-01-02 15:04:05 -0700"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func isNotFoundOutput(stderr string) bool {
	s := strings.ToLower(strings.TrimSpace(stderr))
	return strings.Contains(s, "no such object") || strings.Contains(s, "no such container") ||
		strings.Contains(s, "no such image") || strings.Contains(s, "no such volume")
}

func isOnlyNotFoundStderr(stderr string) bool {
	sawAny := false
	for _, line := range strings.Split(stderr, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		sawAny = true
		if !isNotFoundOutput(line) {
			return false
		}
	}
	return sawAny
}
