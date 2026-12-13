package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/reconciler"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
)

// Options configures the top-level Agent runtime.
type Options struct {
	NodeName      string
	Namespace     string
	HealthAddr    string
	Config        *config.Config
	KubeClient    kubernetes.Interface
	DynamicClient dynamic.Interface
	Logger        *slog.Logger
}

// Agent runs on each GPU node as a DaemonSet pod, coordinating disk scanning,
// fsnotify watching, Node label watching, downloads, and status reconciliation.
type Agent struct {
	opts       Options
	logger     *slog.Logger
	scanner    *scanner.Scanner
	downloads  *downloader.Manager
	reconciler *reconciler.Reconciler
	triggerCh  chan struct{}
	ready      atomic.Bool
}

func New(opts Options) *Agent {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	a := &Agent{
		opts:      opts,
		logger:    logger,
		triggerCh: make(chan struct{}, 1),
	}

	a.scanner = scanner.New(opts.Config, logger.With("component", "scanner"))
	res := resolver.NewChainResolver(opts.Config, opts.DynamicClient, opts.KubeClient, opts.Namespace)
	a.downloads = downloader.NewManager(
		opts.Config,
		res,
		downloader.NewMultiFetcher(opts.Config.Downloader),
		a.TriggerReconcile,
		logger.With("component", "downloader"),
	)
	a.reconciler = reconciler.New(
		opts.NodeName,
		opts.Config,
		opts.KubeClient,
		opts.DynamicClient,
		a.scanner,
		a.downloads,
		logger.With("component", "reconciler"),
	)
	return a
}

// TriggerReconcile requests an asynchronous reconciliation pass (coalesced).
func (a *Agent) TriggerReconcile() {
	select {
	case a.triggerCh <- struct{}{}:
	default:
	}
}

// Run starts all agent loops and blocks until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	a.logger.Info(
		"starting model-store-agent",
		"node", a.opts.NodeName,
		"modelDirs", a.opts.Config.ModelDirs,
		"labelPrefix", a.opts.Config.LabelPrefix,
		"downloaderEnabled", a.opts.Config.DownloaderEnabled(),
	)

	// Start healthz/readyz/status HTTP server if configured.
	if a.opts.HealthAddr != "" {
		srv := a.newHTTPServer(a.opts.HealthAddr)
		go func() {
			a.logger.Info("health server listening", "addr", a.opts.HealthAddr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.logger.Error("health server failed", "err", err)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}

	// Perform initial reconcile synchronously before marking ready.
	if err := a.reconcileWithTimeout(ctx); err != nil {
		a.logger.Error("initial reconcile failed (will retry)", "err", err)
	} else {
		a.ready.Store(true)
	}

	// Start fsnotify disk watcher (Phase 1).
	go func() {
		if err := a.scanner.Watch(ctx, a.TriggerReconcile); err != nil {
			a.logger.Warn("disk watcher stopped with error; relying on periodic scan", "err", err)
		}
	}()

	// Start own Node label watcher (Phase 2: pending / deleting / cancel).
	if a.opts.DynamicClient != nil {
		go a.reconciler.WatchResources(ctx, v1alpha1.ModelTaskGVR, a.TriggerReconcile)
		go a.reconciler.WatchResources(ctx, v1alpha1.NodeModelGVR, a.TriggerReconcile)
	}
	if a.opts.Config.DownloaderEnabled() || a.opts.DynamicClient != nil {
		go a.reconciler.WatchOwnNode(ctx, a.TriggerReconcile)
	}

	ticker := time.NewTicker(a.opts.Config.ScanInterval.Duration)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			a.logger.Info("model-store-agent shutting down")
			return nil
		case <-a.triggerCh:
			if err := a.reconcileWithTimeout(ctx); err != nil {
				a.logger.Error("reconcile failed", "err", err)
			} else {
				a.ready.Store(true)
			}
		case <-ticker.C:
			if err := a.reconcileWithTimeout(ctx); err != nil {
				a.logger.Error("periodic reconcile failed", "err", err)
			} else {
				a.ready.Store(true)
			}
		}
	}
}

func (a *Agent) reconcileWithTimeout(parentCtx context.Context) error {
	reqCtx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()
	return a.reconciler.ReconcileOnce(reqCtx, parentCtx)
}

func (a *Agent) newHTTPServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !a.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.reconciler.LastState())
	})
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
}
