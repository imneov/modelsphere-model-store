package scanner

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
)

// CompletenessResult captures the outcome of inspecting a model directory.
type CompletenessResult struct {
	// Err retains filesystem failures so callers can distinguish inaccessible files.
	Err          error
	State        v1alpha1.ModelState
	Format       string
	SizeBytes    int64
	FileCount    int
	LastModified time.Time
	Message      string
}

type weightIndex struct {
	WeightMap map[string]string `json:"weight_map"`
}

// CheckCompleteness inspects dir using filesystem metadata and small index JSON
// files only (no heavy digest hashing) and returns whether the weights are ready.
func CheckCompleteness(dir string, cfg config.CompletenessConfig, now time.Time) CompletenessResult {
	if now.IsZero() {
		now = time.Now()
	}

	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return CompletenessResult{State: v1alpha1.StateIncomplete, Message: fmt.Sprintf("resolve directory failed: %v", err), Err: err}
	}
	dir = resolvedDir

	var (
		totalSize    int64
		fileCount    int
		lastMod      time.Time
		tempFiles    []string
		recentFiles  []string
		safetensors  []string
		ggufs        []string
		hasConfig    bool
		hasReadyMark bool
		hasStIndex   bool
		hasPtIndex   bool
		hasPipeline  bool
		hasWeight    bool
		hasPtBin     bool
	)

	topEntries, err := os.ReadDir(dir)
	if err != nil {
		return CompletenessResult{
			Err:     err,
			State:   v1alpha1.StateIncomplete,
			Message: fmt.Sprintf("read directory failed: %v", err),
		}
	}

	// Quick top-level presence detection for canonical HuggingFace/ModelScope/GGUF layouts.
	for _, entry := range topEntries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if cfg.ReadyMarkerFile != "" && name == cfg.ReadyMarkerFile {
			hasReadyMark = true
		}
		switch name {
		case "model_index.json":
			hasPipeline = true
		case "config.json":
			hasConfig = true
		case "model.safetensors.index.json":
			hasStIndex = true
		case "pytorch_model.bin.index.json":
			hasPtIndex = true
		case "pytorch_model.bin":
			if info, infoErr := os.Stat(filepath.Join(dir, name)); infoErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				hasPtBin = true
			}
		}
		if strings.HasSuffix(lower, ".safetensors") {
			if info, infoErr := os.Stat(filepath.Join(dir, name)); infoErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				safetensors = append(safetensors, name)
			}
		}
		if strings.HasSuffix(lower, ".gguf") {
			if info, infoErr := os.Stat(filepath.Join(dir, name)); infoErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				ggufs = append(ggufs, name)
			}
		}
	}

	// Walk entire model directory for size, file count, temp markers, and recent writes.
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if info.Mode().IsRegular() && info.Size() > 0 {
			switch strings.ToLower(filepath.Ext(d.Name())) {
			case ".safetensors", ".bin", ".gguf", ".pt", ".pth":
				hasWeight = true
			}
		}
		fileCount++
		totalSize += info.Size()
		if info.ModTime().After(lastMod) {
			lastMod = info.ModTime()
		}

		name := d.Name()
		lower := strings.ToLower(name)
		for _, suf := range cfg.IgnoreTempSuffixes {
			if suf != "" && strings.HasSuffix(lower, strings.ToLower(suf)) {
				tempFiles = append(tempFiles, name)
				break
			}
		}
		if cfg.RequireStableWindow.Duration > 0 {
			if age := now.Sub(info.ModTime()); age >= 0 && age < cfg.RequireStableWindow.Duration {
				recentFiles = append(recentFiles, name)
			}
		}
		return nil
	})

	res := CompletenessResult{
		SizeBytes:    totalSize,
		FileCount:    fileCount,
		LastModified: lastMod,
	}
	if walkErr != nil {
		res.State = v1alpha1.StateIncomplete
		res.Message = fmt.Sprintf("read model files failed: %v", walkErr)
		res.Err = walkErr
		return res
	}

	if fileCount == 0 {
		res.State = v1alpha1.StateIncomplete
		res.Format = "empty"
		res.Message = "directory is empty"
		return res
	}

	if len(tempFiles) > 0 {
		sort.Strings(tempFiles)
		res.State = v1alpha1.StateIncomplete
		res.Message = fmt.Sprintf("temporary download file present: %s", tempFiles[0])
		return res
	}

	if len(recentFiles) > 0 {
		sort.Strings(recentFiles)
		res.State = v1alpha1.StateIncomplete
		res.Message = fmt.Sprintf("files modified within stability window (%s): %s", cfg.RequireStableWindow.Duration, recentFiles[0])
		return res
	}

	// Diffusers pipeline components are relative to the pipeline root.
	if hasPipeline {
		res.State = v1alpha1.StateIncomplete
		res.Format = "diffusers"
		raw, err := os.ReadFile(filepath.Join(dir, "model_index.json"))
		if err != nil {
			res.Message = fmt.Sprintf("read model_index.json: %v", err)
			res.Err = err
			return res
		}
		var components map[string]any
		if err := json.Unmarshal(raw, &components); err != nil || components == nil {
			res.Message = "model_index.json must contain a JSON object"
			return res
		}
		for key, value := range components {
			if strings.HasPrefix(key, "_") {
				continue
			}
			subfolder := key
			if entry, ok := value.([]any); ok && len(entry) > 2 {
				if options, ok := entry[2].(map[string]any); ok {
					if name, ok := options["subfolder"].(string); ok && name != "" {
						subfolder = name
					}
				}
			}
			componentDir := filepath.Join(dir, subfolder)
			rel, err := filepath.Rel(dir, componentDir)
			if err != nil || filepath.IsAbs(subfolder) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				res.Message = fmt.Sprintf("component %q references path outside model dir: %q", key, subfolder)
				return res
			}
			componentDir, err = filepath.EvalSymlinks(componentDir)
			if err != nil {
				res.Message = fmt.Sprintf("component %q directory unavailable: %v", key, err)
				res.Err = err
				return res
			}
			rel, err = filepath.Rel(dir, componentDir)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				res.Message = fmt.Sprintf("component %q resolves outside model dir", key)
				return res
			}
			entries, err := os.ReadDir(componentDir)
			if err != nil || len(entries) == 0 {
				res.Message = fmt.Sprintf("component %q directory is missing, unreadable or empty", key)
				res.Err = err
				return res
			}
			for _, entry := range entries {
				if entry.Name() == "model.safetensors.index.json" || entry.Name() == "pytorch_model.bin.index.json" {
					if err := verifyWeightIndex(componentDir, entry.Name()); err != nil {
						res.Message = fmt.Sprintf("component %q: %v", key, err)
						res.Err = err
						return res
					}
				}
			}
		}
		if !hasWeight {
			res.Message = "no non-empty regular weight file found in Diffusers pipeline"
			return res
		}
		res.State = v1alpha1.StateReady
		res.Message = "all Diffusers components and weight shards verified"
		return res
	}

	// Explicit marker overrides format heuristics (useful for custom/multimodal layouts).
	if hasReadyMark {
		res.State = v1alpha1.StateReady
		res.Format = "marker"
		res.Message = fmt.Sprintf("verified by marker %s", cfg.ReadyMarkerFile)
		return res
	}

	// Safetensors sharded model.
	if hasStIndex {
		res.Format = "safetensors"
		if !hasConfig {
			res.State = v1alpha1.StateIncomplete
			res.Message = "missing config.json alongside model.safetensors.index.json"
			return res
		}
		if err := verifyWeightIndex(dir, "model.safetensors.index.json"); err != nil {
			res.State = v1alpha1.StateIncomplete
			res.Message = err.Error()
			res.Err = err
			return res
		}
		res.State = v1alpha1.StateReady
		res.Message = "all safetensors shards verified"
		return res
	}

	// Single / unindexed safetensors model.
	if hasConfig && len(safetensors) > 0 {
		res.State = v1alpha1.StateReady
		res.Format = "safetensors"
		res.Message = fmt.Sprintf("config.json and %d safetensors file(s) present", len(safetensors))
		return res
	}

	// PyTorch sharded model.
	if hasPtIndex {
		res.Format = "pytorch"
		if !hasConfig {
			res.State = v1alpha1.StateIncomplete
			res.Message = "missing config.json alongside pytorch_model.bin.index.json"
			return res
		}
		if err := verifyWeightIndex(dir, "pytorch_model.bin.index.json"); err != nil {
			res.State = v1alpha1.StateIncomplete
			res.Message = err.Error()
			res.Err = err
			return res
		}
		res.State = v1alpha1.StateReady
		res.Message = "all pytorch shards verified"
		return res
	}

	// Standalone checkpoints (for example LoRA) do not require config.json.
	if !hasConfig && len(safetensors) > 0 {
		res.State = v1alpha1.StateReady
		res.Format = "safetensors"
		res.Message = fmt.Sprintf("%d standalone safetensors file(s) present", len(safetensors))
		return res
	}

	// Single PyTorch bin model.
	if hasConfig && hasPtBin {
		res.State = v1alpha1.StateReady
		res.Format = "pytorch"
		res.Message = "config.json and pytorch_model.bin present"
		return res
	}

	// GGUF model (typically standalone weight file(s), no config.json required).
	if len(ggufs) > 0 {
		res.State = v1alpha1.StateReady
		res.Format = "gguf"
		res.Message = fmt.Sprintf("%d gguf file(s) present", len(ggufs))
		return res
	}

	res.State = v1alpha1.StateIncomplete
	res.Format = "unknown"
	res.Message = "no complete weight set found (expected safetensors/pytorch/gguf or marker)"
	return res
}

func verifyWeightIndex(dir, indexName string) error {
	raw, err := os.ReadFile(filepath.Join(dir, indexName))
	if err != nil {
		return fmt.Errorf("read %s: %w", indexName, err)
	}
	var idx weightIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return fmt.Errorf("parse %s: %w", indexName, err)
	}
	if len(idx.WeightMap) == 0 {
		return fmt.Errorf("%s has empty weight_map", indexName)
	}

	shards := make(map[string]struct{}, len(idx.WeightMap))
	for _, shard := range idx.WeightMap {
		if shard != "" {
			shards[shard] = struct{}{}
		}
	}

	var missing []string
	var empty []string
	cleanRoot := filepath.Clean(dir)
	for shard := range shards {
		cleanShard := filepath.Clean(filepath.Join(cleanRoot, shard))
		if !strings.HasPrefix(cleanShard, cleanRoot+string(filepath.Separator)) {
			return fmt.Errorf("%s references path outside model dir: %q", indexName, shard)
		}
		info, statErr := os.Stat(cleanShard)
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				return fmt.Errorf("inspect shard %s: %w", shard, statErr)
			}
			missing = append(missing, shard)
			continue
		}
		if info.IsDir() || info.Size() == 0 {
			empty = append(empty, shard)
		}
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing %d/%d shards (e.g. %s)", len(missing), len(shards), missing[0])
	}
	if len(empty) > 0 {
		sort.Strings(empty)
		return fmt.Errorf("%d/%d shards are empty (e.g. %s)", len(empty), len(shards), empty[0])
	}
	return nil
}

// looksLikeModelDir reports whether dir directly contains any model indicator
// file (meaning it is a model leaf rather than an org grouping directory).
func looksLikeModelDir(dir string, cfg config.CompletenessConfig) (hasIndicator bool, hasAnyFile bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		hasAnyFile = true
		name := e.Name()
		lower := strings.ToLower(name)
		if cfg.ReadyMarkerFile != "" && name == cfg.ReadyMarkerFile {
			return true, true
		}
		if name == "config.json" ||
			name == "model_index.json" ||
			name == "model.safetensors.index.json" ||
			name == "pytorch_model.bin.index.json" ||
			name == "pytorch_model.bin" ||
			strings.HasSuffix(lower, ".safetensors") ||
			strings.HasSuffix(lower, ".gguf") {
			return true, true
		}
		for _, suf := range cfg.IgnoreTempSuffixes {
			if suf != "" && strings.HasSuffix(lower, strings.ToLower(suf)) {
				return true, true
			}
		}
	}
	return false, hasAnyFile
}
