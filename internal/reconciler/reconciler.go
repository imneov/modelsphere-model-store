package reconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/scanner"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// Reconciler synchronizes local model disk state and download workers with
// this node's Kubernetes Node labels and its NodeModel CR.
type Reconciler struct {
	nodeName   string
	cfg        *config.Config
	kubeClient kubernetes.Interface
	dynClient  dynamic.Interface
	scanner    *scanner.Scanner
	downloads  *downloader.Manager
	logger     *slog.Logger

	reconcileMu sync.Mutex
	lastStateMu sync.RWMutex
	lastState   MergedState
}

func New(
	nodeName string,
	cfg *config.Config,
	kubeClient kubernetes.Interface,
	dynClient dynamic.Interface,
	sc *scanner.Scanner,
	dl *downloader.Manager,
	logger *slog.Logger,
) *Reconciler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		nodeName:   nodeName,
		cfg:        cfg,
		kubeClient: kubeClient,
		dynClient:  dynClient,
		scanner:    sc,
		downloads:  dl,
		logger:     logger,
	}
}

// LastState returns the most recently reconciled snapshot for /status debugging.
func (r *Reconciler) LastState() MergedState {
	r.lastStateMu.RLock()
	defer r.lastStateMu.RUnlock()
	return r.lastState
}

// ReconcileOnce runs a single full pass:
//  1. Read this Node from Kubernetes.
//  2. Scan local modelDirs.
//  3. Process label-driven Phase 2 intents (pending, downloading recovery, deleting, cancel).
//  4. Patch only owned Node labels (prefix: model.modelsphere.dev/*).
//  5. Upsert this node's NodeModel CR with OwnerReference -> Node (automatic GC on node deletion).
func (r *Reconciler) ReconcileOnce(ctx context.Context, bgCtx context.Context) error {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()

	if bgCtx == nil {
		bgCtx = ctx
	}

	// A failed JSON Patch test can be reported as Invalid (422), while ordinary
	// optimistic-lock failures use Conflict. Re-read and recompute all intents.
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsInvalid(err)
	}, func() error {
		return r.reconcileOnce(ctx, bgCtx)
	})
}

func (r *Reconciler) reconcileOnce(ctx context.Context, bgCtx context.Context) error {
	node, err := r.kubeClient.CoreV1().Nodes().Get(ctx, r.nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %q: %w", r.nodeName, err)
	}

	diskSnap := r.scanner.Scan()
	if r.dynClient != nil {
		u, err := r.dynClient.Resource(v1alpha1.NodeModelGVR).Get(ctx, r.nodeName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("get NodeModel %q registered paths: %w", r.nodeName, err)
		}
		if err == nil {
			nm, err := v1alpha1.NodeModelFromUnstructured(u)
			if err != nil {
				return err
			}
			for _, registered := range nm.Spec.RegisteredPaths {
				if _, exists := diskSnap.Models[registered.Key]; exists {
					continue
				}
				name := registered.Name
				if name == "" {
					name = filepath.Base(registered.Path)
				}
				dm, accessible := r.scanner.ScanExternalPath(registered.Path, registered.Key, name)
				if !accessible {
					dm = scanner.DiskModel{
						Key: registered.Key, Name: name, RelPath: name,
						RootDir: filepath.Dir(registered.Path), FullPath: registered.Path,
						State: v1alpha1.StateReady, Format: "local-registered",
						Message: "Registered external local directory (outside agent modelDirs mount)",
					}
					if registered.AddedAt != nil {
						dm.LastModified = registered.AddedAt.Time
					}
				}
				diskSnap.Models[registered.Key] = dm
			}
		}
	}

	// Process label-driven download/delete/cancel intents before merging final state.
	if r.downloads != nil && r.cfg.DownloaderEnabled() {
		r.processNodeLabelIntents(bgCtx, node, &diskSnap)
	}

	var jobs map[string]downloader.JobSnapshot
	if r.downloads != nil {
		jobs = r.downloads.Snapshot()
	}

	merged := MergeState(r.nodeName, r.cfg.LabelPrefix, diskSnap, jobs, time.Now())

	if err := r.syncNodeLabels(ctx, node, merged.DesiredLabels); err != nil {
		return fmt.Errorf("sync node labels: %w", err)
	}

	if r.dynClient != nil {
		if err := r.syncNodeModelCR(ctx, node, merged.Status); err != nil {
			// Log warning if CRD isn't installed yet so Phase 1 node labeling keeps working even without CRDs.
			if apierrors.IsNotFound(err) {
				r.logger.Warn("NodeModel CRD not found in cluster; skipping NodeModel status sync", "err", err)
			} else {
				return fmt.Errorf("sync NodeModel CR: %w", err)
			}
		}
	}

	r.lastStateMu.Lock()
	r.lastState = merged
	r.lastStateMu.Unlock()
	return nil
}

func (r *Reconciler) processNodeLabelIntents(bgCtx context.Context, node *corev1.Node, diskSnap *scanner.Snapshot) {
	owned := make(map[string]string)
	for k, v := range node.Labels {
		if mk, ok := labelkey.SplitFullKey(r.cfg.LabelPrefix, k); ok {
			owned[mk] = v
		}
	}

	jobs := r.downloads.Snapshot()

	// 1. Handle explicit cancel / failed label clearing when user removed the label from the Node.
	for k, job := range jobs {
		_, labelPresent := owned[k]
		if !labelPresent {
			switch job.State {
			case v1alpha1.StatePending, v1alpha1.StateDownloading:
				r.logger.Info("node label removed during active download; cancelling", "key", k)
				r.downloads.Cancel(k)
			case v1alpha1.StateFailed:
				r.logger.Info("failed node label removed; clearing failed state", "key", k)
				r.downloads.ClearFailed(k)
			}
		}
	}

	// 2. Handle pending / downloading (restart recovery) / deleting labels on the Node.
	for k, val := range owned {
		switch v1alpha1.ModelState(val) {
		case v1alpha1.StateDeleting:
			dm, hasDisk := diskSnap.Models[k]
			rootDir, relPath := "", ""
			if hasDisk {
				rootDir, relPath = dm.RootDir, dm.RelPath
			}
			if err := r.downloads.DeleteModel(k, rootDir, relPath); err != nil {
				r.logger.Error("explicit model deletion failed", "key", k, "err", err)
				// Keep the delete intent visible and retry it on the next pass.
				dm.Key = k
				dm.State = v1alpha1.StateDeleting
				dm.Message = err.Error()
				diskSnap.Models[k] = dm
			} else {
				delete(diskSnap.Models, k)
			}

		case v1alpha1.StatePending:
			// A timeout may finish while the last published intent is still pending.
			// Only retry a failed attempt after we have published its failure and
			// the user has changed that failed label back to pending.
			if job, exists := jobs[k]; exists && job.State == v1alpha1.StateFailed &&
				r.LastState().DesiredLabels[labelkey.FullKey(r.cfg.LabelPrefix, k)] != string(v1alpha1.StateFailed) {
				continue
			}
			if dm, hasDisk := diskSnap.Models[k]; hasDisk && dm.State == v1alpha1.StateReady {
				// Already complete on disk; MergeState will promote label directly to ready.
				continue
			}
			r.downloads.StartDownload(bgCtx, k)

		case v1alpha1.StateDownloading:
			if dm, hasDisk := diskSnap.Models[k]; hasDisk && dm.State == v1alpha1.StateReady {
				continue
			}
			if _, hasJob := jobs[k]; !hasJob {
				// Agent restarted mid-download: seamlessly resume download.
				r.logger.Info("recovering interrupted download after agent restart", "key", k)
				r.downloads.StartDownload(bgCtx, k)
			}
		}
	}
}

func (r *Reconciler) syncNodeLabels(ctx context.Context, node *corev1.Node, desired map[string]string) error {
	existing := node.Labels
	var ops []jsonPatchOp

	// If the node has no labels map at all and we need to add labels, initialize /metadata/labels first.
	if existing == nil && len(desired) > 0 {
		ops = append(ops, jsonPatchOp{
			Op:    "add",
			Path:  "/metadata/labels",
			Value: map[string]string{},
		})
	}

	// Sort keys for deterministic patch payloads.
	desiredKeys := make([]string, 0, len(desired))
	for k := range desired {
		desiredKeys = append(desiredKeys, k)
	}
	sort.Strings(desiredKeys)

	for _, fullKey := range desiredKeys {
		wantVal := desired[fullKey]
		curVal, exists := existing[fullKey]
		if exists && curVal == wantVal {
			continue
		}
		op := "add"
		if exists {
			op = "replace"
		}
		ops = append(ops, jsonPatchOp{
			Op:    op,
			Path:  "/metadata/labels/" + escapeJSONPointer(fullKey),
			Value: wantVal,
		})
	}

	// Remove stale labels under our prefix that are no longer desired (e.g. model deleted on disk).
	existingKeys := make([]string, 0, len(existing))
	for k := range existing {
		if _, ok := labelkey.SplitFullKey(r.cfg.LabelPrefix, k); ok {
			existingKeys = append(existingKeys, k)
		}
	}
	sort.Strings(existingKeys)

	for _, fullKey := range existingKeys {
		if _, keep := desired[fullKey]; !keep {
			ops = append(ops, jsonPatchOp{
				Op:   "remove",
				Path: "/metadata/labels/" + escapeJSONPointer(fullKey),
			})
		}
	}

	if len(ops) == 0 {
		return nil
	}

	// Protect the observation used to build this patch, including newly added
	// user intents and changes to labels we intend to remove.
	ops = append([]jsonPatchOp{{
		Op: "test", Path: "/metadata/resourceVersion", Value: node.ResourceVersion,
	}}, ops...)
	payload, err := json.Marshal(ops)
	if err != nil {
		return fmt.Errorf("marshal node label patch: %w", err)
	}
	_, err = r.kubeClient.CoreV1().Nodes().Patch(ctx, r.nodeName, types.JSONPatchType, payload, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch node %q labels: %w", r.nodeName, err)
	}
	r.logger.Info("patched node model labels", "node", r.nodeName, "ops", len(ops))
	return nil
}

func (r *Reconciler) syncNodeModelCR(ctx context.Context, node *corev1.Node, status v1alpha1.NodeModelStatus) error {
	res := r.dynClient.Resource(v1alpha1.NodeModelGVR)
	ownerRef := buildNodeOwnerRef(node)

	existingU, err := res.Get(ctx, r.nodeName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get NodeModel %q: %w", r.nodeName, err)
		}
		// Create new NodeModel owned by Node (no finalizers -> K8s GC auto-deletes when Node is deleted).
		nm := &v1alpha1.NodeModel{
			ObjectMeta: metav1.ObjectMeta{
				Name:            r.nodeName,
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Status: status,
		}
		u, convErr := nm.ToUnstructured()
		if convErr != nil {
			return convErr
		}
		createdU, createErr := res.Create(ctx, u, metav1.CreateOptions{})
		if createErr != nil {
			return fmt.Errorf("create NodeModel %q: %w", r.nodeName, createErr)
		}
		// Also update status subresource because APIServer ignores status on Create when subresources.status is enabled.
		createdNM, decErr := v1alpha1.NodeModelFromUnstructured(createdU)
		if decErr != nil {
			return decErr
		}
		createdNM.Status = status
		statusU, convErr := createdNM.ToUnstructured()
		if convErr != nil {
			return convErr
		}
		if _, statusErr := res.UpdateStatus(ctx, statusU, metav1.UpdateOptions{}); statusErr != nil {
			return fmt.Errorf("update status on new NodeModel %q: %w", r.nodeName, statusErr)
		}
		return nil
	}

	nm, err := v1alpha1.NodeModelFromUnstructured(existingU)
	if err != nil {
		return err
	}

	// Ensure OwnerReference matches current Node UID (e.g. if Node was recreated with the same name).
	if !hasMatchingOwnerRef(nm.OwnerReferences, ownerRef) {
		nm.OwnerReferences = []metav1.OwnerReference{ownerRef}
		u, convErr := nm.ToUnstructured()
		if convErr != nil {
			return convErr
		}
		updatedU, updErr := res.Update(ctx, u, metav1.UpdateOptions{})
		if updErr != nil {
			return fmt.Errorf("update NodeModel %q ownerReference: %w", r.nodeName, updErr)
		}
		nm, err = v1alpha1.NodeModelFromUnstructured(updatedU)
		if err != nil {
			return err
		}
	}

	if statusEquivalent(nm.Status, status) {
		return nil
	}

	nm.Status = status
	statusU, convErr := nm.ToUnstructured()
	if convErr != nil {
		return convErr
	}
	if _, err := res.UpdateStatus(ctx, statusU, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update NodeModel %q status: %w", r.nodeName, err)
	}
	return nil
}

// WatchOwnNode watches this Node's label changes in Kubernetes and invokes
// onLabelChange whenever any prefix-owned label changes (triggering Phase 2 downloads/deletes).
func (r *Reconciler) WatchOwnNode(ctx context.Context, onLabelChange func()) {
	fieldSel := fields.OneTermEqualSelector("metadata.name", r.nodeName).String()
	lastOwned := map[string]string{}

	for {
		if ctx.Err() != nil {
			return
		}

		w, err := r.kubeClient.CoreV1().Nodes().Watch(ctx, metav1.ListOptions{
			FieldSelector: fieldSel,
		})
		if err != nil {
			r.logger.Warn("node watch failed, retrying", "node", r.nodeName, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}

	watchLoop:
		for {
			select {
			case <-ctx.Done():
				w.Stop()
				return
			case ev, ok := <-w.ResultChan():
				if !ok {
					break watchLoop
				}
				if ev.Type != watch.Added && ev.Type != watch.Modified {
					continue
				}
				node, ok := ev.Object.(*corev1.Node)
				if !ok {
					continue
				}
				curOwned := make(map[string]string)
				for k, v := range node.Labels {
					if mk, ok := labelkey.SplitFullKey(r.cfg.LabelPrefix, k); ok {
						curOwned[mk] = v
					}
				}
				if !reflect.DeepEqual(curOwned, lastOwned) {
					lastOwned = curOwned
					onLabelChange()
				}
			}
		}
		w.Stop()

		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func buildNodeOwnerRef(node *corev1.Node) metav1.OwnerReference {
	controller := true
	blockOwner := false
	return metav1.OwnerReference{
		APIVersion:         "v1",
		Kind:               "Node",
		Name:               node.Name,
		UID:                node.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwner,
	}
}

func hasMatchingOwnerRef(refs []metav1.OwnerReference, want metav1.OwnerReference) bool {
	for _, ref := range refs {
		if ref.Kind == want.Kind && ref.Name == want.Name && ref.UID == want.UID {
			return true
		}
	}
	return false
}

// statusEquivalent compares two NodeModelStatus objects ignoring LastSyncTime and per-entry UpdatedAt
// so idle periodic scans do not churn etcd.
func statusEquivalent(a, b v1alpha1.NodeModelStatus) bool {
	if a.NodeName != b.NodeName ||
		a.TotalCount != b.TotalCount ||
		a.ReadyCount != b.ReadyCount ||
		a.DownloadingCount != b.DownloadingCount ||
		len(a.Models) != len(b.Models) ||
		len(a.Disks) != len(b.Disks) {
		return false
	}
	for i := range a.Disks {
		if a.Disks[i] != b.Disks[i] {
			return false
		}
	}
	for i := range a.Models {
		ma, mb := a.Models[i], b.Models[i]
		ma.UpdatedAt, mb.UpdatedAt = nil, nil
		if !reflect.DeepEqual(ma, mb) {
			return false
		}
	}
	return true
}

func escapeJSONPointer(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	s = strings.ReplaceAll(s, "/", "~1")
	return s
}
