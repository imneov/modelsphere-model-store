package downloader

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
)

// JobSnapshot is an immutable view of a download or delete task tracked by Manager.
type JobSnapshot struct {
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
	Message         string
	UpdatedAt       time.Time
}

type activeJob struct {
	snap   JobSnapshot
	cancel context.CancelFunc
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

	mu   sync.RWMutex
	jobs map[string]*activeJob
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
		cfg:      cfg,
		resolver: res,
		fetcher:  fetcher,
		logger:   logger,
		onChange: onChange,
		sem:      make(chan struct{}, maxConc),
		jobs:     make(map[string]*activeJob),
	}
}

// Snapshot returns a copy of all currently tracked jobs (pending, downloading, failed, deleting).
func (m *Manager) Snapshot() map[string]JobSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]JobSnapshot, len(m.jobs))
	for k, j := range m.jobs {
		out[k] = j.snap
	}
	return out
}

// StartDownload schedules a label-triggered download for key if one is not already active.
// If a previous attempt failed, calling StartDownload again (e.g. when label is reset to
// "pending") retries the download.
func (m *Manager) StartDownload(parentCtx context.Context, key string) {
	if !m.cfg.DownloaderEnabled() {
		return
	}

	m.mu.Lock()
	if existing, ok := m.jobs[key]; ok {
		if existing.snap.State == v1alpha1.StatePending || existing.snap.State == v1alpha1.StateDownloading {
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
	m.jobs[key] = job
	m.mu.Unlock()

	m.onChange()
	go m.runDownload(jobCtx, key, job)
}

func (m *Manager) runDownload(ctx context.Context, key string, job *activeJob) {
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
		m.removeIfCurrent(key, job)
		return
	}

	// 1. Resolve model source.
	if m.resolver == nil {
		m.failJob(key, job, "no model source resolver configured")
		return
	}
	src, err := m.resolver.Resolve(ctx, key)
	if err != nil {
		m.failJob(key, job, fmt.Sprintf("resolve source: %v", err))
		return
	}

	// 2. Compute paths strictly inside the user-configured target modelDir.
	stagingRoot := filepath.Join(src.TargetDir, m.cfg.Downloader.StagingDirName)
	stagingDir := filepath.Join(stagingRoot, filepath.FromSlash(src.TargetSubdir))
	finalDir := filepath.Join(src.TargetDir, filepath.FromSlash(src.TargetSubdir))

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
	lockFile, err := acquireModelLock(stagingRoot, key)
	if err != nil {
		m.failJob(key, job, fmt.Sprintf("acquire lock: %v", err))
		return
	}
	defer releaseModelLock(lockFile)

	// If the final directory is ALREADY complete on disk, promote immediately without re-downloading.
	checkCfg := m.cfg.Completeness
	checkCfg.RequireStableWindow = config.Duration{Duration: 0}
	if existing := scanner.CheckCompleteness(finalDir, checkCfg, time.Now()); existing.State == v1alpha1.StateReady {
		m.logger.Info("model already complete on disk, skipping download", "key", key, "path", finalDir)
		m.removeIfCurrent(key, job)
		m.onChange()
		return
	}

	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		m.failJob(key, job, fmt.Sprintf("create staging dir %s: %v", stagingDir, err))
		return
	}

	m.updateJob(key, job, func(s *JobSnapshot) {
		s.RelPath = src.TargetSubdir
		s.RootDir = src.TargetDir
		s.FullPath = finalDir
		s.StagingDir = stagingDir
		s.SourceURI = src.URI
		s.Revision = src.Revision
		s.ExpectedBytes = src.SizeBytes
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

	if fetchErr != nil {
		if ctx.Err() != nil {
			// Cancelled intentionally: clean up staging dir and remove job.
			_ = os.RemoveAll(stagingDir)
			m.removeIfCurrent(key, job)
			m.onChange()
			return
		}
		m.failJob(key, job, fmt.Sprintf("download failed: %v", fetchErr))
		return
	}

	// 6. Verify downloaded weights with Phase 1 CompletenessChecker before atomic promote.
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
	m.removeIfCurrent(key, job)
	m.onChange()
}

// Cancel cancels an active download for key and cleans up its staging directory.
// It NEVER deletes already-completed weights in finalDir.
func (m *Manager) Cancel(key string) {
	m.mu.Lock()
	job, ok := m.jobs[key]
	if !ok {
		m.mu.Unlock()
		return
	}
	stagingDir := job.snap.StagingDir
	cancel := job.cancel
	delete(m.jobs, key)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stagingDir != "" {
		_ = os.RemoveAll(stagingDir)
	}
	m.onChange()
}

// ClearFailed removes a failed job record when the user clears the failed label.
func (m *Manager) ClearFailed(key string) {
	m.mu.Lock()
	if job, ok := m.jobs[key]; ok && job.snap.State == v1alpha1.StateFailed {
		delete(m.jobs, key)
	}
	m.mu.Unlock()
}

// DeleteModel explicitly deletes a model's weights and staging files on disk
// (only called when a node label is explicitly set to "deleting").
func (m *Manager) DeleteModel(key, rootDir, relPath string) error {
	m.Cancel(key)

	if rootDir == "" || relPath == "" {
		// Nothing on disk to delete; remove any matching staging directories across modelDirs.
		for _, dir := range m.cfg.ModelDirs {
			cand := filepath.Join(dir, m.cfg.Downloader.StagingDirName, key)
			if ensureStrictlyInside(filepath.Join(dir, m.cfg.Downloader.StagingDirName), cand) == nil {
				_ = os.RemoveAll(cand)
			}
		}
		m.onChange()
		return nil
	}

	if !m.cfg.IsConfiguredModelDir(rootDir) {
		return fmt.Errorf("refusing to delete outside configured modelDirs: %q", rootDir)
	}

	stagingRoot := filepath.Join(rootDir, m.cfg.Downloader.StagingDirName)
	stagingDir := filepath.Join(stagingRoot, filepath.FromSlash(relPath))
	if ensureStrictlyInside(stagingRoot, stagingDir) == nil {
		_ = os.RemoveAll(stagingDir)
	}

	finalDir := filepath.Join(rootDir, filepath.FromSlash(relPath))
	if err := ensureStrictlyInside(rootDir, finalDir); err != nil {
		return fmt.Errorf("refusing unsafe delete target: %w", err)
	}
	if err := os.RemoveAll(finalDir); err != nil {
		return fmt.Errorf("remove model dir %s: %w", finalDir, err)
	}

	// Clean up empty org parent dir if nested (e.g. /data/model/Qwen when empty).
	parent := filepath.Dir(finalDir)
	if filepath.Clean(parent) != filepath.Clean(rootDir) {
		if entries, err := os.ReadDir(parent); err == nil && len(entries) == 0 {
			_ = os.Remove(parent)
		}
	}

	m.logger.Info("explicitly deleted model from disk", "key", key, "path", finalDir)
	m.onChange()
	return nil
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
			bytes := dirSize(stagingDir)
			changed := false
			m.updateJob(key, job, func(s *JobSnapshot) {
				if s.DownloadedBytes != bytes {
					s.DownloadedBytes = bytes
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
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if cleanTarget == cleanRoot {
		return fmt.Errorf("target %q equals root %q", cleanTarget, cleanRoot)
	}
	if !strings.HasPrefix(cleanTarget, cleanRoot+string(filepath.Separator)) {
		return fmt.Errorf("target %q escapes root %q", cleanTarget, cleanRoot)
	}
	return nil
}

func acquireModelLock(stagingRoot, key string) (*os.File, error) {
	lockDir := filepath.Join(stagingRoot, ".locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(lockDir, key+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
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

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
