package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

// DiskModel is a single model directory discovered on local disk.
type DiskModel struct {
	Key          string
	Name         string
	RelPath      string
	RootDir      string
	FullPath     string
	State        v1alpha1.ModelState
	Format       string
	SizeBytes    int64
	FileCount    int
	LastModified time.Time
	Message      string
}

// Snapshot is the complete local disk observation produced by one scan pass.
type Snapshot struct {
	ScannedAt time.Time
	Disks     []v1alpha1.DiskStatus
	Models    map[string]DiskModel // keyed by encoded label key
}

// Scanner inspects configured modelDirs and watches filesystem events.
type Scanner struct {
	cfg    *config.Config
	logger *slog.Logger
	nowFn  func() time.Time
}

func New(cfg *config.Config, logger *slog.Logger) *Scanner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scanner{
		cfg:    cfg,
		logger: logger,
		nowFn:  time.Now,
	}
}

// ScanExternalPath inspects an explicitly registered host directory, preserving
// host paths in the observation even when accessed through a host-root mount.
func (s *Scanner) ScanExternalPath(hostPath, key, name string) (DiskModel, bool) {
	return s.inspectRegistration(hostPath, key, name)
}

// InspectRegistration reports file state without treating an invisible host path
// as missing. Direct mounts take precedence over an optional host-root mount.
func (s *Scanner) InspectRegistration(hostPath, key, name string) DiskModel {
	model, _ := s.inspectRegistration(hostPath, key, name)
	return model
}

func (s *Scanner) inspectRegistration(hostPath, key, name string) (DiskModel, bool) {
	model := DiskModel{Key: key, Name: name, RelPath: name,
		RootDir: filepath.Dir(hostPath), FullPath: hostPath, State: "unknown"}
	visible := s.depthUnderRoots(hostPath) >= 0
	inspectPath := hostPath
	info, err := os.Stat(inspectPath)
	if os.IsNotExist(err) && s.cfg.HostRootPath != "" {
		rootInfo, rootErr := os.Stat(s.cfg.HostRootPath)
		if rootErr != nil {
			model.Message = "host-root mount unavailable: " + rootErr.Error()
			return model, false
		}
		if !rootInfo.IsDir() {
			model.Message = "host-root mount is not a directory"
			return model, false
		}
		visible = true
		inspectPath = filepath.Join(s.cfg.HostRootPath, hostPath)
		info, err = os.Stat(inspectPath)
	}
	if err != nil {
		if os.IsNotExist(err) && visible {
			model.State = "absent"
			model.Message = "registered path does not exist"
		} else {
			model.Message = "registered path is not accessible: " + err.Error()
		}
		return model, false
	}
	if !info.IsDir() {
		model.State = v1alpha1.StateIncomplete
		model.Message = "registered path is not a directory"
		return model, false
	}
	check := CheckCompleteness(inspectPath, s.cfg.Completeness, s.nowFn())
	model.State, model.Format = check.State, check.Format
	model.SizeBytes, model.FileCount = check.SizeBytes, check.FileCount
	model.LastModified, model.Message = check.LastModified, check.Message
	var pathErr *os.PathError
	if errors.As(check.Err, &pathErr) && !os.IsNotExist(pathErr) {
		model.State = "unknown"
		return model, false
	}
	return model, true
}

// Scan inspects all configured modelDirs and returns a fresh Snapshot.
func (s *Scanner) Scan() Snapshot {
	now := s.nowFn()
	snap := Snapshot{
		ScannedAt: now,
		Disks:     make([]v1alpha1.DiskStatus, 0, len(s.cfg.ModelDirs)),
		Models:    make(map[string]DiskModel),
	}

	ignoreSet := s.ignoreDirSet()

	for _, root := range s.cfg.ModelDirs {
		if ds, ok := statDisk(root); ok {
			snap.Disks = append(snap.Disks, ds)
		}
		if _, err := os.Stat(root); err != nil {
			s.logger.Warn("modelDir not accessible during scan", "dir", root, "err", err)
			continue
		}
		s.scanDir(root, root, 1, ignoreSet, now, snap.Models)
	}
	return snap
}

func (s *Scanner) scanDir(rootDir, currentDir string, depth int, ignoreSet map[string]struct{}, now time.Time, out map[string]DiskModel) {
	entries, err := os.ReadDir(currentDir)
	if err != nil {
		s.logger.Warn("failed to read directory", "dir", currentDir, "err", err)
		return
	}

	for _, entry := range entries {
		if !scanDirectoryEntry(rootDir, currentDir, entry) {
			continue
		}
		name := entry.Name()
		if s.shouldIgnoreDir(name, ignoreSet) {
			continue
		}

		fullPath := filepath.Join(currentDir, name)
		hasIndicator, hasAnyFile := looksLikeModelDir(fullPath, s.cfg.Completeness)

		// Treat directory as a model leaf if:
		// 1) It contains recognizable model files, OR
		// 2) We reached maxDepth, OR
		// 3) It contains no subdirectories (so it's a leaf dir).
		hasSubdir := false
		if !hasIndicator && depth < s.cfg.MaxDepth {
			if subEntries, subErr := os.ReadDir(fullPath); subErr == nil {
				for _, se := range subEntries {
					if !s.shouldIgnoreDir(se.Name(), ignoreSet) && scanDirectoryEntry(rootDir, fullPath, se) {
						hasSubdir = true
						break
					}
				}
			}
		}

		if !hasIndicator && hasSubdir && depth < s.cfg.MaxDepth {
			s.scanDir(rootDir, fullPath, depth+1, ignoreSet, now, out)
			continue
		}

		if !hasIndicator && !hasAnyFile && !s.cfg.Completeness.ReportEmptyDirs {
			continue
		}

		rel, relErr := filepath.Rel(rootDir, fullPath)
		if relErr != nil {
			continue
		}
		relPath := labelkey.CleanRelPath(rel)
		key := labelkey.Encode(relPath)
		if key == "" {
			continue
		}

		check := CheckCompleteness(fullPath, s.cfg.Completeness, now)
		if check.FileCount == 0 && !s.cfg.Completeness.ReportEmptyDirs {
			continue
		}

		dm := DiskModel{
			Key:          key,
			Name:         relPath,
			RelPath:      relPath,
			RootDir:      rootDir,
			FullPath:     fullPath,
			State:        check.State,
			Format:       check.Format,
			SizeBytes:    check.SizeBytes,
			FileCount:    check.FileCount,
			LastModified: check.LastModified,
			Message:      check.Message,
		}

		// If the same key exists in multiple modelDirs, prefer a ready entry.
		if prev, exists := out[key]; exists {
			if prev.State == v1alpha1.StateReady && dm.State != v1alpha1.StateReady {
				continue
			}
		}
		out[key] = dm
	}
}

// scanDirectoryEntry accepts directory aliases within the root, but never an
// alias back to an ancestor. Track ancestors per path so org aliases remain visible.
func scanDirectoryEntry(rootDir, parent string, entry os.DirEntry) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false
	}
	path := filepath.Join(parent, entry.Name())
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	root, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	for ancestor := filepath.Clean(parent); ; ancestor = filepath.Dir(ancestor) {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err != nil || resolved == target {
			return false
		}
		if ancestor == filepath.Clean(rootDir) || ancestor == filepath.Dir(ancestor) {
			break
		}
	}
	return true
}

func (s *Scanner) ignoreDirSet() map[string]struct{} {
	set := map[string]struct{}{
		"lost+found":                    {},
		s.cfg.Downloader.StagingDirName: {},
	}
	for _, d := range s.cfg.IgnoreDirs {
		if d != "" {
			set[d] = struct{}{}
		}
	}
	return set
}

func (s *Scanner) shouldIgnoreDir(baseName string, ignoreSet map[string]struct{}) bool {
	if strings.HasPrefix(baseName, ".") {
		return true
	}
	_, ignored := ignoreSet[baseName]
	return ignored
}

// StatDisk returns total and available bytes on the filesystem backing path.
func StatDisk(path string) (v1alpha1.DiskStatus, bool) {
	return statDisk(path)
}

func statDisk(path string) (v1alpha1.DiskStatus, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return v1alpha1.DiskStatus{}, false
	}
	bsize := uint64(st.Bsize)
	return v1alpha1.DiskStatus{
		Path:           path,
		TotalBytes:     int64(st.Blocks * bsize),
		AvailableBytes: int64(st.Bavail * bsize),
	}, true
}

// Watch monitors all configured modelDirs (up to maxDepth) using fsnotify and
// triggers onChange after DebounceInterval whenever files or directories change.
// It blocks until ctx is cancelled.
func (s *Scanner) Watch(ctx context.Context, onChange func()) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()

	ignoreSet := s.ignoreDirSet()
	addWatches := func() {
		for _, root := range s.cfg.ModelDirs {
			s.addWatchRecursive(watcher, root, 0, ignoreSet)
		}
	}
	addWatches()

	debounce := s.cfg.DebounceInterval.Duration
	if debounce <= 0 {
		debounce = 3 * time.Second
	}

	var timer *time.Timer
	var timerCh <-chan time.Time

	resetTimer := func() {
		if timer == nil {
			timer = time.NewTimer(debounce)
			timerCh = timer.C
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(debounce)
		}
	}

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return nil
		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			// Ignore events inside hidden/staging directories to avoid noisy churn during downloads.
			if s.isInsideIgnoredPath(ev.Name, ignoreSet) {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, statErr := os.Stat(ev.Name); statErr == nil && info.IsDir() {
					if depth := s.depthUnderRoots(ev.Name); depth >= 0 && depth <= s.cfg.MaxDepth {
						s.addWatchRecursive(watcher, ev.Name, depth, ignoreSet)
					}
				}
			}
			resetTimer()
		case watchErr, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			s.logger.Warn("fsnotify watcher error", "err", watchErr)
		case <-timerCh:
			timerCh = nil
			timer = nil
			addWatches()
			onChange()
		}
	}
}

func (s *Scanner) addWatchRecursive(w *fsnotify.Watcher, dir string, depth int, ignoreSet map[string]struct{}) {
	if _, err := os.Stat(dir); err != nil {
		return
	}
	_ = w.Add(dir)
	if depth >= s.cfg.MaxDepth {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || s.shouldIgnoreDir(e.Name(), ignoreSet) {
			continue
		}
		s.addWatchRecursive(w, filepath.Join(dir, e.Name()), depth+1, ignoreSet)
	}
}

func (s *Scanner) isInsideIgnoredPath(p string, ignoreSet map[string]struct{}) bool {
	clean := filepath.Clean(p)
	for _, root := range s.cfg.ModelDirs {
		rel, err := filepath.Rel(root, clean)
		if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
			continue
		}
		for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
			if s.shouldIgnoreDir(seg, ignoreSet) {
				return true
			}
		}
		return false
	}
	return false
}

func (s *Scanner) depthUnderRoots(p string) int {
	clean := filepath.Clean(p)
	for _, root := range s.cfg.ModelDirs {
		rel, err := filepath.Rel(root, clean)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		if rel == "." {
			return 0
		}
		return len(strings.Split(filepath.ToSlash(rel), "/"))
	}
	return -1
}

// SortedKeys returns deterministic sorted keys from a Snapshot.
func (snap Snapshot) SortedKeys() []string {
	keys := make([]string, 0, len(snap.Models))
	for k := range snap.Models {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
