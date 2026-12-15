package v1alpha1

import (
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ModelState represents the lifecycle state of a model on a node and is used
// both as the Node label value and inside NodeModel.status.models[].state.
type ModelState string

const (
	StatePending     ModelState = "pending"
	StateDownloading ModelState = "downloading"
	StateReady       ModelState = "ready"
	StateIncomplete  ModelState = "incomplete"
	StateFailed      ModelState = "failed"
	StateDeleting    ModelState = "deleting"
)

// IsValidState reports whether s is a recognized model-store label value.
func IsValidState(s string) bool {
	switch ModelState(s) {
	case StatePending, StateDownloading, StateReady, StateIncomplete, StateFailed, StateDeleting:
		return true
	default:
		return false
	}
}

// NodeModel is the cluster-scoped observed inventory of models on one Node.
// Its OwnerReference points to the Node so Kubernetes GC automatically deletes
// it if the Node is removed.
type NodeModel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeModelSpec   `json:"spec,omitempty"`
	Status            NodeModelStatus `json:"status,omitempty"`
}

// RegisteredLocalPath records a host directory explicitly registered on a node.
type RegisteredLocalPath struct {
	Key     string       `json:"key"`
	Name    string       `json:"name"`
	Path    string       `json:"path"`
	AddedAt *metav1.Time `json:"addedAt,omitempty"`
}

type NodeModelSpec struct {
	RegisteredPaths []RegisteredLocalPath       `json:"registeredPaths,omitempty"`
	Demands         map[string]SchedulingDemand `json:"demands,omitempty"`
}

type SchedulingDemand struct {
	ServiceReferences int  `json:"serviceReferences,omitempty"`
	DeploymentPlanned bool `json:"deploymentPlanned,omitempty"`
	PrewarmRequested  bool `json:"prewarmRequested,omitempty"`
	WakeOnDemand      bool `json:"wakeOnDemand,omitempty"`
	Evict             bool `json:"evict,omitempty"`
}

type FileStatus struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

type SchedulingStatus struct {
	Eligible   bool         `json:"eligible"`
	GraceUntil *metav1.Time `json:"graceUntil,omitempty"`
}

type NodeModelStatus struct {
	NodeName         string           `json:"nodeName"`
	LastSyncTime     *metav1.Time     `json:"lastSyncTime,omitempty"`
	TotalCount       int              `json:"totalCount"`
	ReadyCount       int              `json:"readyCount"`
	DownloadingCount int              `json:"downloadingCount"`
	Disks            []DiskStatus     `json:"disks,omitempty"`
	Models           []NodeModelEntry `json:"models,omitempty"`
}

type DiskStatus struct {
	Path           string `json:"path"`
	TotalBytes     int64  `json:"totalBytes"`
	AvailableBytes int64  `json:"availableBytes"`
}

type NodeModelEntry struct {
	Key             string           `json:"key"`
	Name            string           `json:"name"`
	RelPath         string           `json:"relPath"`
	RootDir         string           `json:"rootDir,omitempty"`
	FullPath        string           `json:"fullPath,omitempty"`
	State           ModelState       `json:"state,omitempty"`
	File            FileStatus       `json:"file,omitempty"`
	Scheduling      SchedulingStatus `json:"scheduling,omitempty"`
	Source          string           `json:"source,omitempty"`
	Revision        string           `json:"revision,omitempty"`
	Format          string           `json:"format,omitempty"`
	SizeBytes       int64            `json:"sizeBytes,omitempty"`
	DownloadedBytes int64            `json:"downloadedBytes,omitempty"`
	ExpectedBytes   int64            `json:"expectedBytes,omitempty"`
	FileCount       int              `json:"fileCount,omitempty"`
	Message         string           `json:"message,omitempty"`
	LastModified    *metav1.Time     `json:"lastModified,omitempty"`
	UpdatedAt       *metav1.Time     `json:"updatedAt,omitempty"`
}

// ModelSource maps a model key to a remote or shared-storage source URI.
type ModelSource struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelSourceSpec `json:"spec,omitempty"`
}

type ModelSourceSpec struct {
	LabelKey       string         `json:"labelKey,omitempty"`
	URI            string         `json:"uri"`
	Revision       string         `json:"revision,omitempty"`
	TargetDir      string         `json:"targetDir,omitempty"`
	TargetSubdir   string         `json:"targetSubdir,omitempty"`
	SizeBytes      int64          `json:"sizeBytes,omitempty"`
	AuthSecretRef  *AuthSecretRef `json:"authSecretRef,omitempty"`
	AllowPatterns  []string       `json:"allowPatterns,omitempty"`
	IgnorePatterns []string       `json:"ignorePatterns,omitempty"`
}

type AuthSecretRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	TokenKey  string `json:"tokenKey,omitempty"`
}

const (
	TaskDownload  = "download"
	TaskVerify    = "verify"
	TaskDelete    = "delete"
	TaskPending   = "pending"
	TaskRunning   = "running"
	TaskVerifying = "verifying"
	TaskSucceeded = "succeeded"
	TaskFailed    = "failed"
	TaskCancelled = "cancelled"
)

// ModelTask is a durable, cluster-scoped operation on one node's model files.
type ModelTask struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelTaskSpec   `json:"spec"`
	Status            ModelTaskStatus `json:"status,omitempty"`
}

type ModelTaskSpec struct {
	NodeName        string `json:"nodeName"`
	ModelKey        string `json:"modelKey"`
	Type            string `json:"type"`
	Path            string `json:"path"`
	SourceRef       string `json:"sourceRef,omitempty"`
	RetryOf         string `json:"retryOf,omitempty"`
	CancelRequested bool   `json:"cancelRequested,omitempty"`
}

type TaskFileProgress struct {
	Path       string `json:"path"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	InProgress bool   `json:"inProgress,omitempty"`
}

type ModelTaskStatus struct {
	State           string             `json:"state,omitempty"`
	Message         string             `json:"message,omitempty"`
	Progress        int                `json:"progress,omitempty"`
	DownloadedBytes int64              `json:"downloadedBytes,omitempty"`
	ExpectedBytes   int64              `json:"expectedBytes,omitempty"`
	FileCount       int                `json:"fileCount,omitempty"`
	CurrentFile     string             `json:"currentFile,omitempty"`
	Files           []TaskFileProgress `json:"files,omitempty"`
	StartedAt       *metav1.Time       `json:"startedAt,omitempty"`
	FinishedAt      *metav1.Time       `json:"finishedAt,omitempty"`
}

func (s ModelTaskStatus) Terminal() bool {
	return s.State == TaskSucceeded || s.State == TaskFailed || s.State == TaskCancelled
}

func (task *ModelTask) ToUnstructured() (*unstructured.Unstructured, error) {
	cp := *task
	cp.APIVersion = SchemeGroupVersion.String()
	cp.Kind = ModelTaskGVK.Kind
	raw, err := json.Marshal(cp)
	if err != nil {
		return nil, fmt.Errorf("marshal ModelTask: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, fmt.Errorf("unmarshal ModelTask map: %w", err)
	}
	return &unstructured.Unstructured{Object: object}, nil
}

func ModelTaskFromUnstructured(u *unstructured.Unstructured) (*ModelTask, error) {
	if u == nil {
		return nil, fmt.Errorf("unstructured object is nil")
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, fmt.Errorf("marshal unstructured ModelTask: %w", err)
	}
	var task ModelTask
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, fmt.Errorf("decode ModelTask: %w", err)
	}
	return &task, nil
}

// ToUnstructured converts a NodeModel to *unstructured.Unstructured for dynamic client usage.
func (nm *NodeModel) ToUnstructured() (*unstructured.Unstructured, error) {
	cp := nm.DeepCopyObjectLike()
	cp.APIVersion = SchemeGroupVersion.String()
	cp.Kind = NodeModelGVK.Kind
	raw, err := json.Marshal(cp)
	if err != nil {
		return nil, fmt.Errorf("marshal NodeModel: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("unmarshal NodeModel map: %w", err)
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// DeepCopyObjectLike returns a shallow/safe copy of NodeModel without mutating the receiver.
func (nm *NodeModel) DeepCopyObjectLike() *NodeModel {
	cp := *nm
	if nm.Spec.Demands != nil {
		cp.Spec.Demands = make(map[string]SchedulingDemand, len(nm.Spec.Demands))
		for key, demand := range nm.Spec.Demands {
			cp.Spec.Demands[key] = demand
		}
	}
	if nm.Spec.RegisteredPaths != nil {
		cp.Spec.RegisteredPaths = make([]RegisteredLocalPath, len(nm.Spec.RegisteredPaths))
		copy(cp.Spec.RegisteredPaths, nm.Spec.RegisteredPaths)
		for i := range cp.Spec.RegisteredPaths {
			cp.Spec.RegisteredPaths[i].AddedAt = nm.Spec.RegisteredPaths[i].AddedAt.DeepCopy()
		}
	}
	return &cp
}

// NodeModelFromUnstructured decodes an *unstructured.Unstructured into a NodeModel.
func NodeModelFromUnstructured(u *unstructured.Unstructured) (*NodeModel, error) {
	if u == nil {
		return nil, fmt.Errorf("unstructured object is nil")
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, fmt.Errorf("marshal unstructured NodeModel: %w", err)
	}
	var out NodeModel
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode NodeModel: %w", err)
	}
	return &out, nil
}

// ModelSourceFromUnstructured decodes an *unstructured.Unstructured into a ModelSource.
func ModelSourceFromUnstructured(u *unstructured.Unstructured) (*ModelSource, error) {
	if u == nil {
		return nil, fmt.Errorf("unstructured object is nil")
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, fmt.Errorf("marshal unstructured ModelSource: %w", err)
	}
	var out ModelSource
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode ModelSource: %w", err)
	}
	return &out, nil
}

// MetaTimePtr converts a non-zero time.Time to *metav1.Time.
func MetaTimePtr(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	mt := metav1.NewTime(t.UTC())
	return &mt
}
