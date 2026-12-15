package downloader

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

// JobSnapshot is an immutable view of a download or delete task tracked by Manager.
type JobSnapshot struct {
	TaskName        string
	Verifying       bool
	Key             string
	RelPath         string
	RootDir         string
	FullPath        string
	StagingDir      string
	SourceURI       string
	Revision        string
	State           v1alpha1.ModelState
	DownloadedBytes int64
	ExpectedBytes   int64
	FileCount       int
	CurrentFile     string
	Files           []v1alpha1.TaskFileProgress
	Message         string
	UpdatedAt       time.Time
}

type activeJob struct {
	snap      JobSnapshot
	cancel    context.CancelFunc
	taskPath  string
	sourceRef string
}

// Manager coordinates bounded concurrent downloads into <targetModelDir>/.staging/<relPath>,
// atomic promotion via same-filesystem rename, cancellation, and explicit deletion.
type Manager struct {
	cfg      *config.Config
	resolver resolver.Resolver
	fetcher  Fetcher
	logger   *slog.Logger
	onChange func()

	sem chan struct{}

	mu         sync.RWMutex
	jobs       map[string]*activeJob
	modelLocks map[string]*sync.Mutex
}

func NewManager(cfg *config.Config, res resolver.Resolver, fetcher Fetcher, onChange func(), logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if fetcher == nil {
		fetcher = NewMultiFetcher(cfg.Downloader)
	}
	if onChange == nil {
		onChange = func() {}
	}
	maxConc := cfg.Downloader.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	return &Manager{
		cfg:        cfg,
		resolver:   res,
		fetcher:    fetcher,
		logger:     logger,
		onChange:   onChange,
		sem:        make(chan struct{}, maxConc),
		jobs:       make(map[string]*activeJob),
		modelLocks: make(map[string]*sync.Mutex),
	}
}

// Snapshot returns a copy of all currently tracked jobs (pending, downloading, failed, deleting).
func (m *Manager) Snapshot() map[string]JobSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]JobSnapshot, len(m.jobs))
	for k, j := range m.jobs {
		snap := j.snap
		if len(j.snap.Files) > 0 {
			snap.Files = append([]v1alpha1.TaskFileProgress(nil), j.snap.Files...)
		}
		out[k] = snap
	}
	return out
}

// StartDownload schedules a label-triggered download for key if one is not already active.
// If a previous attempt failed, calling StartDownload again (e.g. when label is reset to
// "pending") retries the download.
func (m *Manager) StartDownload(parentCtx context.Context, key string) {
	m.startDownload(parentCtx, key, nil)
}

// StartTaskDownload schedules a download whose durable result belongs to task.
func (m *Manager) StartTaskDownload(parentCtx context.Context, task *v1alpha1.ModelTask) {
	m.startDownload(parentCtx, task.Spec.ModelKey, task)
}

func (m *Manager) startDownload(parentCtx context.Context, key string, task *v1alpha1.ModelTask) {
	if !m.cfg.DownloaderEnabled() {
		return
	}

	m.mu.Lock()
	if existing, ok := m.jobs[key]; ok {
		if existing.snap.TaskName != "" {
			m.mu.Unlock()
			return
		}
		if existing.snap.State == v1alpha1.StatePending || existing.snap.State == v1alpha1.StateDownloading || existing.snap.State == v1alpha1.StateDeleting {
			m.mu.Unlock()
			return
		}
		if existing.cancel != nil {
			existing.cancel()
		}
	}

	jobCtx, cancel := context.WithTimeout(parentCtx, m.cfg.Downloader.Timeout.Duration)
	job := &activeJob{
		snap: JobSnapshot{
			Key:       key,
			State:     v1alpha1.StatePending,
			Message:   "queued for download",
			UpdatedAt: time.Now(),
		},
		cancel: cancel,
	}
	if task != nil {
		job.snap.TaskName = task.Name
		job.taskPath = task.Spec.Path
		job.sourceRef = task.Spec.SourceRef
	}
	m.jobs[key] = job
	m.mu.Unlock()

	m.onChange()
	go m.runDownload(jobCtx, key, job)
}

func (m *Manager) runDownload(ctx context.Context, key string, job *activeJob) {
	lock := m.modelLock(key)
	lock.Lock()
	defer lock.Unlock()
	if ctx.Err() != nil {
		m.finishContext(ctx, key, job)
		return
	}

	defer func() {
		if job.cancel != nil {
			job.cancel()
		}
	}()

	// Acquire download concurrency slot.
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		m.finishContext(ctx, key, job)
		return
	}

	// 1. Resolve model source.
	if m.resolver == nil {
		m.failJob(key, job, "no model source resolver configured")
		return
	}
	var src *resolver.ResolvedSource
	var err error
	if job.sourceRef != "" {
		if explicit, ok := m.resolver.(interface {
			ResolveSourceRef(context.Context, string, string) (*resolver.ResolvedSource, error)
		}); ok {
			src, err = explicit.ResolveSourceRef(ctx, key, job.sourceRef)
		} else {
			err = fmt.Errorf("resolver does not support explicit ModelSource references")
		}
	} else {
		src, err = m.resolver.Resolve(ctx, key)
	}
	if err != nil {
		if ctx.Err() != nil {
			m.finishContext(ctx, key, job)
			return
		}
		m.failJob(key, job, fmt.Sprintf("resolve source: %v", err))
		return
	}

	if ctx.Err() != nil {
		m.finishContext(ctx, key, job)
		return
	}
	if !m.cfg.IsConfiguredModelDir(src.TargetDir) {
		m.failJob(key, job, "source target is outside configured modelDirs")
		return
	}
	// 2. Compute paths strictly inside the user-configured target modelDir.
	stagingRoot := filepath.Join(src.TargetDir, m.cfg.Downloader.StagingDirName)
	stagingDir := filepath.Join(stagingRoot, filepath.FromSlash(src.TargetSubdir))
	finalDir := filepath.Join(src.TargetDir, filepath.FromSlash(src.TargetSubdir))
	if job.snap.TaskName != "" && (!filepath.IsAbs(job.taskPath) || filepath.Clean(job.taskPath) != finalDir) {
		m.failJob(key, job, "task path does not match resolved managed target")
		return
	}

	if err := ensureStrictlyInside(src.TargetDir, stagingDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe staging path: %v", err))
		return
	}
	if err := ensureStrictlyInside(stagingRoot, stagingDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe staging path: %v", err))
		return
	}
	if err := ensureStrictlyInside(src.TargetDir, finalDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe target path: %v", err))
		return
	}

	// 3. Disk space preflight check on the target modelDir mount.
	if ds, ok := scanner.StatDisk(src.TargetDir); ok {
		needed := src.SizeBytes + m.cfg.Downloader.MinFreeBytes
		if ds.AvailableBytes < needed {
			m.failJob(key, job, fmt.Sprintf(
				"insufficient disk space on %s: available=%d bytes, required=%d bytes (model=%d + minFree=%d)",
				src.TargetDir, ds.AvailableBytes, needed, src.SizeBytes, m.cfg.Downloader.MinFreeBytes,
			))
			return
		}
	}

	// 4. Acquire per-model advisory file lock inside <targetModelDir>/.staging/.locks/
	if err := ensureStrictlyInside(src.TargetDir, filepath.Join(stagingRoot, ".locks", key+".lock")); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe lock path: %v", err))
		return
	}
	lockFile, err := acquireModelLock(stagingRoot, key, false)
	if err != nil {
		m.failJob(key, job, fmt.Sprintf("acquire lock: %v", err))
		return
	}
	defer releaseModelLock(lockFile)
	m.updateJob(key, job, func(s *JobSnapshot) {
		s.RelPath = src.TargetSubdir
		s.RootDir = src.TargetDir
		s.FullPath = finalDir
		s.StagingDir = stagingDir
		s.SourceURI = src.URI
		s.Revision = src.Revision
		s.ExpectedBytes = src.SizeBytes
	})

	// If the final directory is ALREADY complete on disk, promote immediately without re-downloading.
	checkCfg := m.cfg.Completeness
	checkCfg.RequireStableWindow = config.Duration{Duration: 0}
	if existing := scanner.CheckCompleteness(finalDir, checkCfg, time.Now()); existing.State == v1alpha1.StateReady {
		m.logger.Info("model already complete on disk, skipping download", "key", key, "path", finalDir)
		m.completeJob(key, job, existing.SizeBytes)
		m.onChange()
		return
	}

	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		m.failJob(key, job, fmt.Sprintf("create staging dir %s: %v", stagingDir, err))
		return
	}

	m.updateJob(key, job, func(s *JobSnapshot) {
		s.State = v1alpha1.StateDownloading
		s.Message = fmt.Sprintf("downloading from %s", src.URI)
		s.UpdatedAt = time.Now()
	})
	m.onChange()

	// 5. Background progress poller on stagingDir while Fetch runs.
	progressStop := make(chan struct{})
	go m.pollStagingProgress(progressStop, key, job, stagingDir)

	fetchErr := m.fetcher.Fetch(ctx, FetchRequest{
		Source:     *src,
		StagingDir: stagingDir,
	})
	close(progressStop)

	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.Canceled) && ensureStrictlyInside(src.TargetDir, stagingDir) == nil {
			_ = os.RemoveAll(stagingDir)
		}
		m.finishContext(ctx, key, job)
		return
	}
	if fetchErr != nil {
		m.failJob(key, job, fmt.Sprintf("download failed: %v", fetchErr))
		return
	}

	// Recheck after fetching, before any replacement or promotion.
	if err := ensureStrictlyInside(src.TargetDir, finalDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe target path: %v", err))
		return
	}
	if err := ensureStrictlyInside(src.TargetDir, stagingDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("unsafe staging path: %v", err))
		return
	}
	// 6. Verify downloaded weights with Phase 1 CompletenessChecker before atomic promote.
	finalProgress := inspectStagingDir(stagingDir)
	m.updateJob(key, job, func(s *JobSnapshot) {
		s.Verifying = true
		if finalProgress.totalBytes > 0 {
			s.DownloadedBytes = finalProgress.totalBytes
		}
		s.FileCount = finalProgress.fileCount
		s.CurrentFile = ""
		s.Files = markFilesSettled(finalProgress.files)
		s.UpdatedAt = time.Now()
		s.Message = "verifying downloaded weights"
	})
	m.onChange()
	comp := scanner.CheckCompleteness(stagingDir, checkCfg, time.Now())
	if comp.State != v1alpha1.StateReady {
		m.failJob(key, job, fmt.Sprintf("downloaded weights failed completeness check: %s", comp.Message))
		return
	}

	// 7. Atomic same-filesystem rename: <targetModelDir>/.staging/<relPath> -> <targetModelDir>/<relPath>.
	if err := os.MkdirAll(filepath.Dir(finalDir), 0o755); err != nil {
		m.failJob(key, job, fmt.Sprintf("create target parent dir: %v", err))
		return
	}
	// If an incomplete directory already occupies finalDir, remove it before atomic rename.
	if _, statErr := os.Stat(finalDir); statErr == nil {
		if rmErr := os.RemoveAll(finalDir); rmErr != nil {
			m.failJob(key, job, fmt.Sprintf("replace existing incomplete dir %s: %v", finalDir, rmErr))
			return
		}
	}
	if err := os.Rename(stagingDir, finalDir); err != nil {
		m.failJob(key, job, fmt.Sprintf("atomic promote %s -> %s failed: %v", stagingDir, finalDir, err))
		return
	}

	m.logger.Info("model download completed and promoted", "key", key, "path", finalDir, "sizeBytes", comp.SizeBytes)
	m.completeJob(key, job, comp.SizeBytes)
	m.onChange()
}

// Cancel cancels an active download for key and cleans up its staging directory.
// It NEVER deletes already-completed weights in finalDir.
func (m *Manager) Cancel(key string) {
	m.mu.Lock()
	job, ok := m.jobs[key]
	if !ok || job.snap.State == v1alpha1.StateDeleting {
		m.mu.Unlock()
		return
	}
	snap := job.snap
	cancel := job.cancel
	cancelling := &activeJob{snap: JobSnapshot{Key: key, State: v1alpha1.StateDeleting}}
	m.jobs[key] = cancelling
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	lock := m.modelLock(key)
	lock.Lock()
	defer lock.Unlock()
	if snap.StagingDir != "" && ensureStrictlyInside(snap.RootDir, snap.StagingDir) == nil {
		_ = os.RemoveAll(snap.StagingDir)
	}

	m.removeIfCurrent(key, cancelling)
	m.onChange()
}

// ClearFailed removes a failed job record when the user clears the failed label.
func (m *Manager) ClearFailed(key string) {
	m.mu.Lock()
	if job, ok := m.jobs[key]; ok && job.snap.State == v1alpha1.StateFailed && job.snap.TaskName == "" {
		delete(m.jobs, key)
	}
	m.mu.Unlock()
}

// ForgetTask releases a terminal snapshot once its result has been persisted.
func (m *Manager) ForgetTask(key, taskName string) {
	m.mu.Lock()
	if job := m.jobs[key]; job != nil && taskName != "" && job.snap.TaskName == taskName &&
		(job.snap.State == v1alpha1.StateReady || job.snap.State == v1alpha1.StateFailed) {
		delete(m.jobs, key)
	}
	m.mu.Unlock()
}

func (m *Manager) completeJob(key string, job *activeJob, sizeBytes int64) {
	if job.snap.TaskName == "" {
		m.removeIfCurrent(key, job)
		return
	}
	m.updateJob(key, job, func(s *JobSnapshot) {
		s.State = v1alpha1.StateReady
		s.Verifying = false
		s.DownloadedBytes = sizeBytes
		s.CurrentFile = ""
		s.Files = markFilesSettled(s.Files)
		s.Message = "download complete"
		s.UpdatedAt = time.Now()
	})
}

// DeleteTaskPath removes exactly one managed model path and its staging path.
func (m *Manager) DeleteTaskPath(key, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("model task path must be absolute")
	}
	path = filepath.Clean(path)
	root, rel := "", ""
	for _, candidate := range m.cfg.ModelDirs {
		if ensureStrictlyInside(candidate, path) != nil {
			continue
		}
		candidateRel, err := filepath.Rel(candidate, path)
		if err != nil {
			return err
		}
		if len(candidate) > len(root) {
			root, rel = candidate, candidateRel
		}
	}
	if root == "" {
		return fmt.Errorf("refusing to delete outside configured modelDirs: %q", path)
	}
	segments := strings.Split(filepath.ToSlash(rel), "/")
	if len(segments) > m.cfg.MaxDepth || labelkey.Encode(filepath.ToSlash(rel)) != key {
		return fmt.Errorf("model task path %q does not match managed model key %q", path, key)
	}
	for _, segment := range segments {
		if strings.HasPrefix(segment, ".") || segment == "lost+found" {
			return fmt.Errorf("model task path contains ignored segment %q", segment)
		}
	}
	stagingRoot := filepath.Join(root, m.cfg.Downloader.StagingDirName)
	stagingDir := filepath.Join(stagingRoot, rel)
	lockPath := filepath.Join(stagingRoot, ".locks", key+".lock")
	for _, target := range []string{path, stagingDir, lockPath} {
		if err := ensureStrictlyInside(root, target); err != nil {
			return fmt.Errorf("unsafe task delete path: %w", err)
		}
	}
	if err := ensureStrictlyInside(stagingRoot, stagingDir); err != nil {
		return err
	}
	m.Cancel(key)
	lock := m.modelLock(key)
	lock.Lock()
	defer lock.Unlock()
	fileLock, err := acquireModelLock(stagingRoot, key, true)
	if err != nil {
		return err
	}
	defer releaseModelLock(fileLock)
	for _, target := range []string{path, stagingDir} {
		if err := ensureStrictlyInside(root, target); err != nil {
			return err
		}
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("remove model dir %s: %w", target, err)
		}
	}
	m.onChange()
	return nil
}

// DeleteModel explicitly deletes a model's weights and staging files on disk
// (only called when a node label is explicitly set to "deleting").
func (m *Manager) DeleteModel(key, rootDir, relPath string) error {
	if rootDir != "" && !m.cfg.IsConfiguredModelDir(rootDir) {
		return fmt.Errorf("refusing to delete outside configured modelDirs: %q", rootDir)
	}
	m.mu.Lock()
	previous := m.jobs[key]
	deleting := &activeJob{snap: JobSnapshot{Key: key, State: v1alpha1.StateDeleting}}
	m.jobs[key] = deleting
	if previous != nil && previous.cancel != nil {
		previous.cancel()
	}
	m.mu.Unlock()
	lock := m.modelLock(key)
	lock.Lock()
	defer lock.Unlock()
	defer m.onChange()
	defer m.removeIfCurrent(key, deleting)

	// The scan may predate promotion. Include configured roots, the source and job paths.
	rels := make(map[string]bool)
	if relPath != "" {
		rels[relPath] = true
	}
	if previous != nil && previous.snap.RelPath != "" {
		rels[previous.snap.RelPath] = true
	}
	if m.resolver != nil {
		ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Downloader.Timeout.Duration)
		src, err := m.resolver.Resolve(ctx, key)
		cancel()
		if err == nil {
			rels[src.TargetSubdir] = true
		}
	}
	if len(rels) == 0 {
		rels[key] = true
	}
	var targets []string
	var fileLocks []*os.File
	defer func() {
		for _, f := range fileLocks {
			releaseModelLock(f)
		}
	}()
	for _, root := range m.cfg.ModelDirs {
		stagingRoot := filepath.Join(root, m.cfg.Downloader.StagingDirName)
		if err := ensureStrictlyInside(root, filepath.Join(stagingRoot, ".locks", key+".lock")); err != nil {
			return err
		}
		f, err := acquireModelLock(stagingRoot, key, true)
		if err != nil {
			return err
		}
		fileLocks = append(fileLocks, f)
		for rel := range rels {
			for _, target := range []string{filepath.Join(root, filepath.FromSlash(rel)), filepath.Join(stagingRoot, filepath.FromSlash(rel))} {
				if err := ensureStrictlyInside(root, target); err != nil {
					return fmt.Errorf("refusing unsafe delete target: %w", err)
				}
				targets = append(targets, target)
			}
		}
	}
	for _, target := range targets {
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("remove model dir %s: %w", target, err)
		}
		parent := filepath.Dir(target)
		if !m.cfg.IsConfiguredModelDir(parent) {
			if entries, err := os.ReadDir(parent); err == nil && len(entries) == 0 {
				_ = os.Remove(parent)
			}
		}
	}
	return nil
}

// modelLock serializes cancellation cleanup, downloads and deletion for a model key.
func (m *Manager) modelLock(key string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.modelLocks[key] == nil {
		m.modelLocks[key] = &sync.Mutex{}
	}
	return m.modelLocks[key]
}

func (m *Manager) finishContext(ctx context.Context, key string, job *activeJob) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		m.failJob(key, job, "download timed out: "+ctx.Err().Error())
	} else {
		m.removeIfCurrent(key, job)
		m.onChange()
	}
}

func (m *Manager) pollStagingProgress(stop <-chan struct{}, key string, job *activeJob, stagingDir string) {
	interval := m.cfg.Downloader.ProgressInterval.Duration
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			prog := inspectStagingDir(stagingDir)
			changed := false
			m.updateJob(key, job, func(s *JobSnapshot) {
				if s.State != v1alpha1.StateDownloading {
					return
				}
				if s.DownloadedBytes != prog.totalBytes ||
					s.FileCount != prog.fileCount ||
					s.CurrentFile != prog.currentFile ||
					!reflect.DeepEqual(s.Files, prog.files) {
					s.DownloadedBytes = prog.totalBytes
					s.FileCount = prog.fileCount
					s.CurrentFile = prog.currentFile
					s.Files = prog.files
					s.UpdatedAt = time.Now()
					changed = true
				}
			})
			if changed {
				m.onChange()
			}
		}
	}
}

func (m *Manager) failJob(key string, job *activeJob, msg string) {
	m.logger.Warn("model download failed", "key", key, "reason", msg)
	m.updateJob(key, job, func(s *JobSnapshot) {
		s.State = v1alpha1.StateFailed
		s.Verifying = false
		s.Message = msg
		s.UpdatedAt = time.Now()
	})
	m.onChange()
}

func (m *Manager) updateJob(key string, job *activeJob, fn func(*JobSnapshot)) {
	m.mu.Lock()
	if cur, ok := m.jobs[key]; ok && cur == job {
		fn(&cur.snap)
	}
	m.mu.Unlock()
}

func (m *Manager) removeIfCurrent(key string, job *activeJob) {
	m.mu.Lock()
	if cur, ok := m.jobs[key]; ok && cur == job {
		delete(m.jobs, key)
	}
	m.mu.Unlock()
}

func ensureStrictlyInside(root, target string) error {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	cleanTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("target %q escapes or equals root %q", target, root)
	}
	// Resolve the nearest existing ancestor even when the target has not been created.
	resolveExisting := func(path string) (string, error) {
		var missing []string
		for {
			_, err := os.Lstat(path)
			if err == nil {
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil {
					return "", err
				}
				for i := len(missing) - 1; i >= 0; i-- {
					resolved = filepath.Join(resolved, missing[i])
				}
				return resolved, nil
			}
			if !os.IsNotExist(err) {
				return "", err
			}
			missing = append(missing, filepath.Base(path))
			path = filepath.Dir(path)
		}
	}
	resolvedRoot, err := resolveExisting(cleanRoot)
	if err != nil {
		return err
	}
	resolvedTarget, err := resolveExisting(cleanTarget)
	if err != nil {
		return err
	}
	resolvedRel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || resolvedRel == "." || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("resolved target %q escapes root %q", resolvedTarget, resolvedRoot)
	}
	// Reject even in-root symlinks: mutable intermediate aliases are not model paths.
	current := cleanRoot
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink component %q", current)
		}
	}
	return nil
}

func acquireModelLock(stagingRoot, key string, wait bool) (*os.File, error) {
	lockDir := filepath.Join(stagingRoot, ".locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(lockDir, key+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if !wait {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), flags); err != nil {
		f.Close()
		return nil, fmt.Errorf("another download holds lock for %q: %w", key, err)
	}
	return f, nil
}

func releaseModelLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

const maxTrackedProgressFiles = 30

type stagingProgress struct {
	totalBytes  int64
	fileCount   int
	currentFile string
	files       []v1alpha1.TaskFileProgress
}

type stagedFileInfo struct {
	path       string
	sizeBytes  int64
	modTime    time.Time
	inProgress bool
}

func isTempDownloadFile(name string) bool {
	lower := strings.ToLower(name)
	for _, suffix := range []string{".part", ".tmp", ".downloading", ".aria2", ".incomplete"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func markFilesSettled(files []v1alpha1.TaskFileProgress) []v1alpha1.TaskFileProgress {
	if len(files) == 0 {
		return nil
	}
	out := make([]v1alpha1.TaskFileProgress, len(files))
	for i, f := range files {
		f.InProgress = false
		out[i] = f
	}
	return out
}

func inspectStagingDir(root string) stagingProgress {
	var out stagingProgress
	var staged []stagedFileInfo
	now := time.Now()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (d.Name() == ".locks" || d.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		size := info.Size()
		out.totalBytes += size
		out.fileCount++
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil || rel == "." {
			rel = d.Name()
		}
		relSlash := filepath.ToSlash(rel)
		inProg := isTempDownloadFile(d.Name())
		staged = append(staged, stagedFileInfo{
			path:       relSlash,
			sizeBytes:  size,
			modTime:    info.ModTime(),
			inProgress: inProg,
		})
		return nil
	})
	if len(staged) == 0 {
		return out
	}
	hasTemp := false
	newestIdx := 0
	for i, f := range staged {
		if f.inProgress {
			hasTemp = true
		}
		if f.modTime.After(staged[newestIdx].modTime) {
			newestIdx = i
		}
	}
	if !hasTemp && now.Sub(staged[newestIdx].modTime) <= 15*time.Second {
		staged[newestIdx].inProgress = true
	}
	sort.Slice(staged, func(i, j int) bool {
		if staged[i].inProgress != staged[j].inProgress {
			return staged[i].inProgress
		}
		if !staged[i].modTime.Equal(staged[j].modTime) {
			return staged[i].modTime.After(staged[j].modTime)
		}
		if staged[i].sizeBytes != staged[j].sizeBytes {
			return staged[i].sizeBytes > staged[j].sizeBytes
		}
		return staged[i].path < staged[j].path
	})
	for _, f := range staged {
		if f.inProgress {
			out.currentFile = f.path
			break
		}
	}
	if out.currentFile == "" {
		out.currentFile = staged[0].path
	}
	limit := len(staged)
	if limit > maxTrackedProgressFiles {
		limit = maxTrackedProgressFiles
	}
	out.files = make([]v1alpha1.TaskFileProgress, limit)
	for i := 0; i < limit; i++ {
		out.files[i] = v1alpha1.TaskFileProgress{
			Path:       staged[i].path,
			SizeBytes:  staged[i].sizeBytes,
			InProgress: staged[i].inProgress,
		}
	}
	return out
}
