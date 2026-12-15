package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

// Server serves the Console model-files plugin backend HTTP API.
// It reads node inventory and records independent agent operations as ModelTasks.
type Server struct {
	cfg            *config.Config
	kubeClient     kubernetes.Interface
	dynClient      dynamic.Interface
	hub            *HubClient
	logger         *slog.Logger
	mux            *http.ServeMux
	agentNamespace string
	agentSelector  string
	catalogMu      sync.Mutex
	taskMu         sync.Mutex
	catalogCache   map[string]recipeCatalogCache
}

type NodeSummary struct {
	Name         string                `json:"name"`
	Ready        bool                  `json:"ready"`
	NodeReady    bool                  `json:"nodeReady"`
	AgentReady   *bool                 `json:"agentReady,omitempty"`
	AgentStatus  string                `json:"agentStatus,omitempty"`
	AgentMessage string                `json:"agentMessage,omitempty"`
	GPUProduct   string                `json:"gpuProduct,omitempty"`
	GPUCount     string                `json:"gpuCount,omitempty"`
	ModelDirs    []string              `json:"modelDirs"`
	Disks        []v1alpha1.DiskStatus `json:"disks,omitempty"`
	ReadyCount   int                   `json:"readyCount"`
}

type RecipeRef struct {
	Catalog      string `json:"catalog"`
	Model        string `json:"model"`
	DisplayName  string `json:"displayName"`
	VariantCount int    `json:"variantCount,omitempty"`
}

type recipeCatalogModel struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"displayName"`
	Variants    []json.RawMessage `json:"variants"`
	Source      struct {
		HF string `json:"hf"`
		MS string `json:"ms"`
	} `json:"source"`
}

type recipeCatalogCache struct {
	checkedAt time.Time
	models    []recipeCatalogModel
}

type recipeCandidate struct {
	ref   RecipeRef
	model recipeCatalogModel
}

type ModelFileItem struct {
	Task              *v1alpha1.ModelTask `json:"task,omitempty"`
	File              v1alpha1.FileStatus `json:"file"`
	Eligible          bool                `json:"eligible"`
	MatchedRecipe     *RecipeRef          `json:"matchedRecipe,omitempty"`
	ID                string              `json:"id"`
	Key               string              `json:"key"`
	Name              string              `json:"name"`
	Source            string              `json:"source"`
	SourceType        string              `json:"sourceType"`
	Node              string              `json:"node"`
	State             v1alpha1.ModelState `json:"state"`
	RelPath           string              `json:"relPath"`
	RootDir           string              `json:"rootDir"`
	FullPath          string              `json:"fullPath"`
	Format            string              `json:"format,omitempty"`
	SizeBytes         int64               `json:"sizeBytes"`
	DownloadedBytes   int64               `json:"downloadedBytes"`
	ExpectedBytes     int64               `json:"expectedBytes"`
	FileCount         int                 `json:"fileCount"`
	Message           string              `json:"message,omitempty"`
	ServiceReferences int                 `json:"serviceReferences,omitempty"`
	InUse             bool                `json:"inUse,omitempty"`
	CreatedAt         string              `json:"createdAt,omitempty"`
	UpdatedAt         string              `json:"updatedAt,omitempty"`
}

type PodReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Phase     string `json:"phase,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type ModelReferenceReport struct {
	Node              string         `json:"node"`
	Key               string         `json:"key"`
	FullPath          string         `json:"fullPath,omitempty"`
	InUse             bool           `json:"inUse"`
	ServiceReferences int            `json:"serviceReferences"`
	DeploymentPlanned bool           `json:"deploymentPlanned,omitempty"`
	PrewarmRequested  bool           `json:"prewarmRequested,omitempty"`
	Pods              []PodReference `json:"pods,omitempty"`
	PodCheckError     string         `json:"podCheckError,omitempty"`
}

type AgentLogsResponse struct {
	Node        string `json:"node"`
	Namespace   string `json:"namespace,omitempty"`
	Pod         string `json:"pod,omitempty"`
	Container   string `json:"container,omitempty"`
	AgentStatus string `json:"agentStatus,omitempty"`
	Lines       int    `json:"lines"`
	Truncated   bool   `json:"truncated,omitempty"`
	Logs        string `json:"logs"`
	Error       string `json:"error,omitempty"`
}

type CreateModelFileRequest struct {
	Prewarm      bool     `json:"prewarm"`
	LocalPath    string   `json:"localPath"`
	Name         string   `json:"name"`
	Source       string   `json:"source"`       // "modelscope" | "huggingface" | "stage" | "s3" | "local"
	Repo         string   `json:"repo"`         // e.g. "Qwen/Qwen2.5-32B-Instruct" or "/mnt/nfs/models/qwen32"
	URI          string   `json:"uri"`          // Optional explicit URI overriding source+repo
	Revision     string   `json:"revision"`     // Optional git revision/branch
	Nodes        []string `json:"nodes"`        // Target Kubernetes node names
	Node         string   `json:"node"`         // Convenience single-node alias
	TargetDir    string   `json:"targetDir"`    // Must be one of configured modelDirs (defaults to ModelDirs[0])
	TargetSubdir string   `json:"targetSubdir"` // Relative directory inside TargetDir
	SizeBytes    int64    `json:"sizeBytes"`
}

type BatchDeleteRequest struct {
	Items      []DeleteTarget `json:"items"`
	DeleteDisk bool           `json:"deleteDisk"`
	Force      bool           `json:"force,omitempty"`
}

type DeleteTarget struct {
	Node string `json:"node"`
	Key  string `json:"key"`
}

func New(cfg *config.Config, kubeClient kubernetes.Interface, dynClient dynamic.Interface, hub *HubClient, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	if hub == nil {
		hub = NewHubClient()
	}
	s := &Server{
		cfg:            cfg,
		kubeClient:     kubeClient,
		dynClient:      dynClient,
		hub:            hub,
		logger:         logger,
		mux:            http.NewServeMux(),
		agentNamespace: detectPodNamespace(),
		agentSelector:  strings.TrimSpace(os.Getenv("AGENT_SELECTOR")),
	}
	s.registerRoutes()
	return s
}

// SetAgentPodLookup configures the namespace and label selector used to inspect
// DaemonSet agent pods for per-node readiness diagnostics.
func (s *Server) SetAgentPodLookup(namespace, selector string) {
	s.agentNamespace = strings.TrimSpace(namespace)
	s.agentSelector = strings.TrimSpace(selector)
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("GET /api/v1/config", s.handleGetConfig)
	s.mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/v1/nodes/{node}/agent-logs", s.handleGetNodeAgentLogs)
	s.mux.HandleFunc("GET /api/v1/model-files", s.handleListModelFiles)
	s.mux.HandleFunc("GET /api/v1/model-files/{node}/{key}/references", s.handleGetModelReferences)
	s.mux.HandleFunc("GET /api/v1/model-tasks", s.handleListModelTasks)
	s.mux.HandleFunc("POST /api/v1/model-tasks/{name}/cancel", s.handleCancelModelTask)
	s.mux.HandleFunc("POST /api/v1/model-tasks/{name}/retry", s.handleRetryModelTask)
	s.mux.HandleFunc("POST /api/v1/model-files", s.handleCreateModelFile)
	s.mux.HandleFunc("DELETE /api/v1/model-files", s.handleBatchDelete)
	s.mux.HandleFunc("DELETE /api/v1/model-files/{node}/{key}", s.handleDeleteModelFile)
	s.mux.HandleFunc("POST /api/v1/model-files/{node}/{key}/retry", s.handleRetryModelFile)
	s.mux.HandleFunc("POST /api/v1/model-files/{node}/{key}/verify", s.handleModelOperation)
	s.mux.HandleFunc("POST /api/v1/model-files/{node}/{key}/prewarm", s.handleModelOperation)
	s.mux.HandleFunc("DELETE /api/v1/model-files/{node}/{key}/prewarm", s.handleModelOperation)
	s.mux.HandleFunc("GET /api/v1/hub/search", s.handleHubSearch)
	s.mux.HandleFunc("GET /api/v1/hub/readme", s.handleHubReadme)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"modelDirs":            s.cfg.ModelDirs,
		"labelPrefix":          s.cfg.LabelPrefix,
		"stagingDirName":       s.cfg.Downloader.StagingDirName,
		"downloaderEnabled":    s.cfg.DownloaderEnabled(),
		"defaultCatalogScheme": s.cfg.DefaultCatalogScheme,
	})
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	nodes, err := s.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("list nodes: %v", err))
		return
	}

	nmByNode := s.listNodeModels(ctx)
	agentByNode, agentChecked := s.inspectAgentPods(ctx)
	out := make([]NodeSummary, 0, len(nodes.Items))
	for i := range nodes.Items {
		n := &nodes.Items[i]
		nodeReady := isNodeReady(n)
		ns := NodeSummary{
			Name:       n.Name,
			Ready:      nodeReady,
			NodeReady:  nodeReady,
			GPUProduct: detectGPUProduct(n.Labels),
			GPUCount:   detectGPUCount(n.Status.Allocatable),
			ModelDirs:  s.cfg.ModelDirs,
		}
		if agentChecked {
			if health, ok := agentByNode[n.Name]; ok {
				ready := health.ready
				ns.AgentReady = &ready
				ns.AgentStatus = health.status
				ns.AgentMessage = health.message
			} else {
				ready := false
				ns.AgentReady = &ready
				ns.AgentStatus = "Missing"
				ns.AgentMessage = "no model-store agent pod scheduled on this node"
			}
		}
		if nm, ok := nmByNode[n.Name]; ok {
			ns.Disks = nm.Status.Disks
			ns.ReadyCount = nm.Status.ReadyCount
		}
		out = append(out, ns)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) handleListModelFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	nodeFilter := strings.TrimSpace(r.URL.Query().Get("node"))
	queryFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	stateFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("state")))

	nodes, err := s.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("list nodes: %v", err))
		return
	}

	nmByNode := s.listNodeModels(ctx)
	msByKey := s.listModelSources(ctx)

	recipes := s.loadRecipeCatalogs(ctx)
	items := make([]ModelFileItem, 0)
	registeredCreated := make(map[string]bool)
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if nodeFilter != "" && n.Name != nodeFilter {
			continue
		}

		seenKeys := make(map[string]struct{})
		if nm, ok := nmByNode[n.Name]; ok {
			registered := make(map[string]v1alpha1.RegisteredLocalPath, len(nm.Spec.RegisteredPaths))
			for _, rp := range nm.Spec.RegisteredPaths {
				registered[rp.Key] = rp
			}
			for _, entry := range nm.Status.Models {
				srcDisplay, srcType := formatSource(entry.Source, msByKey[entry.Key])
				rp, hasRegistered := registered[entry.Key]
				if hasRegistered {
					if filepath.Clean(entry.FullPath) != filepath.Clean(rp.Path) {
						continue
					}
					if _, _, inside := s.configuredLocalPath(rp.Path); !inside {
						srcDisplay, srcType = "Local (手动添加)", "local-registered"
					}
				}
				seenKeys[entry.Key] = struct{}{}
				item := ModelFileItem{
					File:            entry.File,
					Eligible:        entry.Scheduling.Eligible && n.Labels[labelkey.FullKey(s.cfg.LabelPrefix, entry.Key)] == "ready",
					ID:              n.Name + "/" + entry.Key,
					Key:             entry.Key,
					Name:            firstNonEmpty(entry.Name, entry.RelPath, entry.Key),
					Source:          srcDisplay,
					SourceType:      srcType,
					Node:            n.Name,
					State:           entry.State,
					RelPath:         firstNonEmpty(entry.RelPath, entry.Key),
					RootDir:         firstNonEmpty(entry.RootDir, s.cfg.ModelDirs[0]),
					FullPath:        firstNonEmpty(entry.FullPath, filepath.Join(firstNonEmpty(entry.RootDir, s.cfg.ModelDirs[0]), firstNonEmpty(entry.RelPath, entry.Key))),
					Format:          entry.Format,
					SizeBytes:       entry.SizeBytes,
					DownloadedBytes: entry.DownloadedBytes,
					ExpectedBytes:   entry.ExpectedBytes,
					FileCount:       entry.FileCount,
					Message:         entry.Message,
				}
				if demand, ok := nm.Spec.Demands[entry.Key]; ok {
					item.ServiceReferences = demand.ServiceReferences
					item.InUse = demand.ServiceReferences > 0 || demand.DeploymentPlanned
				}
				source := entry.Source
				ms := msByKey[entry.Key]
				if ms != nil {
					if source == "" || source == "local" {
						source = ms.Spec.URI
					}
					if item.ExpectedBytes <= 0 && ms.Spec.SizeBytes > 0 {
						item.ExpectedBytes = ms.Spec.SizeBytes
					}
				}
				if (item.State == v1alpha1.StateDownloading || item.State == v1alpha1.StatePending) && item.ExpectedBytes <= 0 {
					item.ExpectedBytes = s.resolveExpectedBytes(ctx, source)
				}
				item.MatchedRecipe = matchRecipe(recipes, item.RelPath, item.Name, source)
				switch {
				case hasRegistered && rp.AddedAt != nil:
					item.CreatedAt = rp.AddedAt.UTC().Format(time.RFC3339)
					registeredCreated[item.ID] = true
				case ms != nil && !ms.CreationTimestamp.IsZero():
					item.CreatedAt = ms.CreationTimestamp.UTC().Format(time.RFC3339)
				case entry.LastModified != nil:
					item.CreatedAt = entry.LastModified.UTC().Format(time.RFC3339)
				case entry.UpdatedAt != nil:
					item.CreatedAt = entry.UpdatedAt.UTC().Format(time.RFC3339)
				}
				if entry.UpdatedAt != nil {
					item.UpdatedAt = entry.UpdatedAt.UTC().Format(time.RFC3339)
				}
				items = append(items, item)
			}
			for _, rp := range nm.Spec.RegisteredPaths {
				if _, exists := seenKeys[rp.Key]; exists {
					continue
				}
				seenKeys[rp.Key] = struct{}{}
				item := ModelFileItem{
					ID: n.Name + "/" + rp.Key, Key: rp.Key, Name: rp.Name,
					Source: "Local (手动添加)", SourceType: "local-registered", Node: n.Name, State: v1alpha1.StatePending,
					RelPath: rp.Name, RootDir: filepath.Dir(rp.Path), FullPath: rp.Path,
					MatchedRecipe: matchRecipe(recipes, rp.Name, rp.Name, ""),
				}
				if demand, ok := nm.Spec.Demands[rp.Key]; ok {
					item.ServiceReferences = demand.ServiceReferences
					item.InUse = demand.ServiceReferences > 0 || demand.DeploymentPlanned
				}
				if rp.AddedAt != nil {
					item.CreatedAt = rp.AddedAt.UTC().Format(time.RFC3339)
					item.UpdatedAt = item.CreatedAt
					registeredCreated[item.ID] = true
				}
				items = append(items, item)
			}
		}

		// Also surface any model.modelsphere.dev/* node labels not yet reflected in NodeModel CR.
		for fullKey, val := range n.Labels {
			mk, ok := labelkey.SplitFullKey(s.cfg.LabelPrefix, fullKey)
			if !ok {
				continue
			}
			if _, already := seenKeys[mk]; already {
				continue
			}
			ms := msByKey[mk]
			srcDisplay, srcType := formatSource("", ms)
			rel := mk
			rootDir := s.cfg.ModelDirs[0]
			if ms != nil {
				if ms.Spec.TargetSubdir != "" {
					rel = ms.Spec.TargetSubdir
				}
				if ms.Spec.TargetDir != "" {
					rootDir = ms.Spec.TargetDir
				}
			}
			source := ""
			createdAt := ""
			if ms != nil {
				source = ms.Spec.URI
				if !ms.CreationTimestamp.IsZero() {
					createdAt = ms.CreationTimestamp.UTC().Format(time.RFC3339)
				}
			}
			items = append(items, ModelFileItem{
				MatchedRecipe: matchRecipe(recipes, rel, rel, source),
				ID:            n.Name + "/" + mk,
				Key:           mk,
				Name:          rel,
				Source:        srcDisplay,
				SourceType:    srcType,
				Node:          n.Name,
				State:         v1alpha1.ModelState(val),
				RelPath:       rel,
				RootDir:       rootDir,
				FullPath:      filepath.Join(rootDir, rel),
				CreatedAt:     createdAt,
			})
		}
	}

	items, err = s.projectTasks(ctx, items, nodeFilter, registeredCreated)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	filtered := make([]ModelFileItem, 0, len(items))
	for _, it := range items {
		if stateFilter != "" && strings.ToLower(string(it.State)) != stateFilter {
			continue
		}
		if queryFilter != "" {
			hay := strings.ToLower(strings.Join([]string{it.Source, it.Node, it.RelPath, it.FullPath, it.Key, it.Name}, " "))
			if !strings.Contains(hay, queryFilter) {
				continue
			}
		}
		filtered = append(filtered, it)
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].UpdatedAt != filtered[j].UpdatedAt {
			return filtered[i].UpdatedAt > filtered[j].UpdatedAt
		}
		return filtered[i].ID < filtered[j].ID
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"items": filtered,
		"total": len(filtered),
	})
}

func (s *Server) handleCreateModelFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req CreateModelFileRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}

	targetNodes := req.Nodes
	if req.Node != "" {
		targetNodes = append(targetNodes, req.Node)
	}
	targetNodes = dedupeStrings(targetNodes)
	if len(targetNodes) == 0 {
		writeError(w, http.StatusBadRequest, "at least one target node is required")
		return
	}
	if err := s.ensureTargetAgentsReady(ctx, targetNodes); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if strings.EqualFold(strings.TrimSpace(req.Source), "local") {
		localPath := strings.TrimSpace(firstNonEmpty(req.LocalPath, req.Repo))
		if !filepath.IsAbs(localPath) {
			writeError(w, http.StatusBadRequest, "localPath must be an absolute path")
			return
		}
		for _, segment := range strings.Split(localPath, "/") {
			if segment == ".." {
				writeError(w, http.StatusBadRequest, "localPath must not contain .. segments")
				return
			}
		}
		localPath = filepath.Clean(localPath)
		if localPath == "/" {
			writeError(w, http.StatusBadRequest, "localPath must not be the filesystem root")
			return
		}
		name := strings.TrimSpace(firstNonEmpty(req.Name, req.TargetSubdir))
		if name == "" {
			name = filepath.Base(localPath)
			if rel, _, inside := s.configuredLocalPath(localPath); inside && rel != "." {
				name = rel
			}
		}
		name = labelkey.CleanRelPath(name)
		key := labelkey.Encode(name)
		if name == "" || key == "" {
			writeError(w, http.StatusBadRequest, "could not derive valid name and label key")
			return
		}
		for _, nodeName := range targetNodes {
			node, err := s.kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				writeError(w, http.StatusBadGateway, fmt.Sprintf("get node %q: %v", nodeName, err))
				return
			}
			if err := s.checkTaskPath(ctx, nodeName, key, "verify", localPath); err != nil {
				writeError(w, taskHTTPStatus(err), err.Error())
				return
			}
			if s.dynClient != nil {
				if err := s.upsertLocalRegistration(ctx, node, key, name, localPath); err != nil {
					writeError(w, taskHTTPStatus(err), fmt.Sprintf("register local path on %q: %v", nodeName, err))
					return
				}
			}
			if _, err := s.enqueueTask(ctx, nodeName, key, "verify", localPath, "", ""); err != nil {
				writeError(w, taskHTTPStatus(err), err.Error())
				return
			}
			if req.Prewarm {
				if err := s.setPrewarm(ctx, nodeName, key); err != nil {
					writeError(w, http.StatusBadGateway, err.Error())
					return
				}
			}
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"key": key, "label": "",
			"source": "local", "fullPath": localPath, "name": name, "nodes": targetNodes,
		})
		return
	}

	targetDir := strings.TrimSpace(req.TargetDir)
	if targetDir == "" {
		targetDir = s.cfg.ModelDirs[0]
	} else {
		targetDir = filepath.Clean(targetDir)
		if !s.cfg.IsConfiguredModelDir(targetDir) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("targetDir %q must be one of configured modelDirs: %v", targetDir, s.cfg.ModelDirs))
			return
		}
	}

	uri, err := buildSourceURI(req.Source, req.Repo, req.URI)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	subdir := strings.TrimSpace(req.TargetSubdir)
	if subdir == "" {
		subdir = defaultSubdirFromURI(uri)
	}
	subdir = labelkey.CleanRelPath(subdir)
	if subdir == "" || strings.HasPrefix(subdir, "..") || strings.Contains(subdir, "/../") || strings.HasPrefix(subdir, ".") {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid targetSubdir %q", req.TargetSubdir))
		return
	}

	key := labelkey.Encode(subdir)
	if key == "" {
		writeError(w, http.StatusBadRequest, "could not derive valid label key from targetSubdir")
		return
	}

	sizeBytes := req.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = s.resolveExpectedBytes(ctx, uri)
	}

	// Upsert ModelSource CR so the node's model-store-agent knows where to fetch from.
	for _, nodeName := range targetNodes {
		if err := s.checkTaskPath(ctx, nodeName, key, "download", filepath.Join(targetDir, subdir)); err != nil {
			writeError(w, taskHTTPStatus(err), err.Error())
			return
		}
	}
	if s.dynClient != nil {
		if err := s.upsertModelSource(ctx, key, uri, req.Revision, targetDir, subdir, sizeBytes); err != nil {
			writeError(w, taskHTTPStatus(err), fmt.Sprintf("upsert ModelSource %q: %v", key, err))
			return
		}
	}

	// Each operation is recorded independently from node inventory.
	sourceRef := toCRName(key)
	if source := s.listModelSources(ctx)[key]; source != nil {
		sourceRef = source.Name
	}
	for _, nodeName := range targetNodes {
		if _, err := s.enqueueTask(ctx, nodeName, key, "download", filepath.Join(targetDir, subdir), sourceRef, ""); err != nil {
			writeError(w, taskHTTPStatus(err), err.Error())
			return
		}
		if req.Prewarm {
			if err := s.setPrewarm(ctx, nodeName, key); err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"key":          key,
		"label":        "",
		"uri":          uri,
		"targetDir":    targetDir,
		"targetSubdir": subdir,
		"fullPath":     filepath.Join(targetDir, subdir),
		"nodes":        targetNodes,
	})
}

func (s *Server) handleDeleteModelFile(w http.ResponseWriter, r *http.Request) {
	node := strings.TrimSpace(r.PathValue("node"))
	key := strings.TrimSpace(r.PathValue("key"))
	deleteDisk := strings.EqualFold(r.URL.Query().Get("deleteDisk"), "true")
	force := strings.EqualFold(r.URL.Query().Get("force"), "true")
	if node == "" || key == "" {
		writeError(w, http.StatusBadRequest, "node and key are required")
		return
	}
	if err := s.applyDeleteWithOptions(r.Context(), node, key, deleteDisk, force); err != nil {
		writeError(w, taskHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": node, "key": key, "deleteDisk": deleteDisk, "force": force})
}

func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	var req BatchDeleteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if len(req.Items) == 0 {
		writeError(w, http.StatusBadRequest, "no items selected")
		return
	}
	for _, item := range req.Items {
		if err := s.applyDeleteWithOptions(r.Context(), item.Node, item.Key, req.DeleteDisk, req.Force); err != nil {
			writeError(w, taskHTTPStatus(err), fmt.Sprintf("delete %s/%s: %v", item.Node, item.Key, err))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": len(req.Items), "deleteDisk": req.DeleteDisk, "force": req.Force})
}

func (s *Server) handleGetModelReferences(w http.ResponseWriter, r *http.Request) {
	node := strings.TrimSpace(r.PathValue("node"))
	key := strings.TrimSpace(r.PathValue("key"))
	if node == "" || key == "" {
		writeError(w, http.StatusBadRequest, "node and key are required")
		return
	}
	report := s.inspectModelReferences(r.Context(), node, key, "")
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleGetNodeAgentLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	node := strings.TrimSpace(r.PathValue("node"))
	if node == "" {
		writeError(w, http.StatusBadRequest, "node is required")
		return
	}
	tailLines := int64(150)
	if raw := strings.TrimSpace(r.URL.Query().Get("tailLines")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
			if parsed < 1 {
				parsed = 1
			}
			if parsed > 500 {
				parsed = 500
			}
			tailLines = parsed
		}
	}
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))

	resp := AgentLogsResponse{
		Node:      node,
		Namespace: s.agentNamespace,
	}
	if s.kubeClient == nil || s.agentNamespace == "" {
		resp.Error = "model-store agent pod namespace is not configured"
		writeJSON(w, http.StatusOK, resp)
		return
	}
	pod, err := s.findAgentPod(ctx, node)
	if err != nil {
		resp.Error = fmt.Sprintf("list agent pods: %v", err)
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if pod == nil {
		resp.AgentStatus = "Missing"
		resp.Error = "no model-store agent pod scheduled on this node"
		writeJSON(w, http.StatusOK, resp)
		return
	}
	health := evaluateAgentPod(pod)
	resp.Pod = pod.Name
	resp.AgentStatus = health.status
	containerName := selectAgentContainer(pod)
	resp.Container = containerName

	logOpts := &corev1.PodLogOptions{
		Container:  containerName,
		TailLines:  &tailLines,
		Timestamps: true,
	}
	stream, err := s.kubeClient.CoreV1().Pods(s.agentNamespace).GetLogs(pod.Name, logOpts).Stream(ctx)
	if err != nil {
		if health.message != "" {
			resp.Error = fmt.Sprintf("%s (%v)", health.message, err)
		} else {
			resp.Error = fmt.Sprintf("read container logs: %v", err)
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	defer stream.Close()

	const maxLogBytes = 256 * 1024
	data, readErr := io.ReadAll(io.LimitReader(stream, maxLogBytes+1))
	if readErr != nil {
		resp.Error = fmt.Sprintf("read log stream: %v", readErr)
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if len(data) > maxLogBytes {
		resp.Truncated = true
		data = data[:maxLogBytes]
	}
	text := strings.TrimRight(string(data), "\n")
	if text != "" {
		lines := strings.Split(text, "\n")
		if query != "" {
			matched := make([]string, 0, len(lines))
			for _, line := range lines {
				if strings.Contains(strings.ToLower(line), query) {
					matched = append(matched, line)
				}
			}
			lines = matched
		}
		resp.Lines = len(lines)
		resp.Logs = strings.Join(lines, "\n")
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRetryModelFile(w http.ResponseWriter, r *http.Request) {
	node := strings.TrimSpace(r.PathValue("node"))
	key := strings.TrimSpace(r.PathValue("key"))
	if node == "" || key == "" {
		writeError(w, http.StatusBadRequest, "node and key are required")
		return
	}
	task, err := s.retryLatestTask(r.Context(), node, key)
	if err != nil {
		writeError(w, taskHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": node, "key": key, "state": v1alpha1.StatePending, "task": task})
}

func (s *Server) handleHubSearch(w http.ResponseWriter, r *http.Request) {
	source := firstNonEmpty(r.URL.Query().Get("source"), "modelscope")
	query := r.URL.Query().Get("q")
	sortBy := firstNonEmpty(r.URL.Query().Get("sort"), "trending")
	quant := r.URL.Query().Get("quant")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))

	res, err := s.hub.Search(r.Context(), source, query, sortBy, quant, page, pageSize)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHubReadme(w http.ResponseWriter, r *http.Request) {
	source := firstNonEmpty(r.URL.Query().Get("source"), "modelscope")
	repo := r.URL.Query().Get("repo")
	res, err := s.hub.FetchReadme(r.Context(), source, repo)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) applyDelete(ctx context.Context, nodeName, key string, deleteDisk bool) error {
	return s.applyDeleteWithOptions(ctx, nodeName, key, deleteDisk, false)
}

func (s *Server) applyDeleteWithOptions(ctx context.Context, nodeName, key string, deleteDisk, force bool) error {
	var modelPath string
	hasReadyDiskFile := false
	if s.dynClient != nil {
		res := s.dynClient.Resource(v1alpha1.NodeModelGVR)
		nm, err := res.Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			model, err := v1alpha1.NodeModelFromUnstructured(nm)
			if err != nil {
				return err
			}
			for _, entry := range model.Status.Models {
				if entry.Key == key {
					if entry.File.State == "ready" || entry.State == v1alpha1.StateReady {
						hasReadyDiskFile = true
					}
					if entry.FullPath != "" {
						modelPath = entry.FullPath
						if rel, _, inside := s.configuredLocalPath(entry.FullPath); !inside || rel == "." {
							deleteDisk = false
						}
					}
				}
			}
			kept := make([]v1alpha1.RegisteredLocalPath, 0, len(model.Spec.RegisteredPaths))
			for _, rp := range model.Spec.RegisteredPaths {
				if rp.Key != key {
					kept = append(kept, rp)
					continue
				}
				modelPath = rp.Path
				if rel, _, inside := s.configuredLocalPath(rp.Path); !inside || rel == "." {
					deleteDisk = false
				}
			}
			// Managed deletion retains registration until the agent removes files.
			if !deleteDisk && len(kept) != len(model.Spec.RegisteredPaths) {
				model.Spec.RegisteredPaths = kept
				converted, err := model.ToUnstructured()
				if err != nil {
					return err
				}
				nm.Object["spec"] = converted.Object["spec"]
				if _, err := res.Update(ctx, nm, metav1.UpdateOptions{}); err != nil {
					return err
				}
			}
		}
	}
	fullKey := labelkey.FullKey(s.cfg.LabelPrefix, key)
	if deleteDisk {
		if modelPath == "" {
			tasks, err := s.listTasks(ctx)
			if err != nil {
				return err
			}
			for i := len(tasks) - 1; i >= 0; i-- {
				if tasks[i].Spec.NodeName == nodeName && tasks[i].Spec.ModelKey == key {
					modelPath = tasks[i].Spec.Path
					break
				}
			}
		}
		if modelPath == "" {
			return fmt.Errorf("model path is not known for %s/%s", nodeName, key)
		}
		if rel, _, inside := s.configuredLocalPath(modelPath); !inside || rel == "." {
			return fmt.Errorf("refusing disk deletion outside a managed model directory")
		}
		if !force {
			if ref := s.inspectModelReferences(ctx, nodeName, key, modelPath); ref.InUse {
				return taskConflict{formatInUseDeleteError(ref)}
			}
		}
		_, err := s.enqueueTask(ctx, nodeName, key, "delete", modelPath, "", "")
		if err != nil {
			return err
		}
		if err := s.updatePrewarm(ctx, nodeName, key, false); err != nil {
			return err
		}
		s.gcOrphanModelSource(ctx, nodeName, key)
		return nil
	}
	if s.dynClient != nil {
		tasks, err := s.listTasks(ctx)
		if err != nil {
			return err
		}
		latest := ""
		for _, task := range tasks {
			if task.Spec.NodeName == nodeName && task.Spec.ModelKey == key {
				latest = task.Name
			}
		}
		for _, task := range tasks {
			if task.Spec.NodeName != nodeName || task.Spec.ModelKey != key {
				continue
			}
			if !task.Status.Terminal() {
				if _, err := s.cancelTask(ctx, task.Name); err != nil {
					return err
				}
			}
			if task.Name == latest && task.Status.State == "failed" {
				if _, err := s.dynClient.Resource(v1alpha1.ModelTaskGVR).Patch(ctx, task.Name, types.MergePatchType, []byte(`{"metadata":{"annotations":{"model.modelsphere.dev/unregistered":"true"}}}`), metav1.PatchOptions{}); err != nil {
					return err
				}
			}
		}
		if err := s.updatePrewarm(ctx, nodeName, key, false); err != nil {
			return err
		}
	}
	if err := s.removeNodeLabel(ctx, nodeName, fullKey); err != nil {
		return err
	}
	if !hasReadyDiskFile {
		s.gcOrphanModelSource(ctx, nodeName, key)
	}
	return nil
}

func (s *Server) gcOrphanModelSource(ctx context.Context, removedNode, key string) {
	if s.dynClient == nil || key == "" {
		return
	}
	ms := s.listModelSources(ctx)[key]
	if ms == nil {
		return
	}
	fullKey := labelkey.FullKey(s.cfg.LabelPrefix, key)

	for otherNode, nm := range s.listNodeModels(ctx) {
		if otherNode == removedNode {
			continue
		}
		for _, entry := range nm.Status.Models {
			if entry.Key == key {
				return
			}
		}
		for _, rp := range nm.Spec.RegisteredPaths {
			if rp.Key == key {
				return
			}
		}
		if d, ok := nm.Spec.Demands[key]; ok && (d.ServiceReferences > 0 || d.DeploymentPlanned || d.PrewarmRequested) {
			return
		}
	}

	if s.kubeClient != nil {
		if nodes, err := s.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err == nil {
			for i := range nodes.Items {
				n := &nodes.Items[i]
				if n.Name == removedNode {
					continue
				}
				if _, exists := n.Labels[fullKey]; exists {
					return
				}
			}
		}
	}

	if tasks, err := s.listTasks(ctx); err == nil {
		for _, task := range tasks {
			if task.Spec.ModelKey != key || task.Spec.NodeName == removedNode {
				continue
			}
			if !task.Status.Terminal() && !task.Spec.CancelRequested && task.Spec.Type != v1alpha1.TaskDelete {
				return
			}
		}
	}

	if err := s.dynClient.Resource(v1alpha1.ModelSourceGVR).Delete(ctx, ms.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		s.logger.Warn("garbage collect orphan ModelSource failed", "name", ms.Name, "key", key, "err", err)
	}
}

func (s *Server) inspectModelReferences(ctx context.Context, nodeName, key, fullPath string) ModelReferenceReport {
	report := ModelReferenceReport{
		Node:     nodeName,
		Key:      key,
		FullPath: fullPath,
	}
	relPath := ""
	if s.dynClient != nil {
		if nm, ok := s.listNodeModels(ctx)[nodeName]; ok {
			if demand, exists := nm.Spec.Demands[key]; exists {
				report.ServiceReferences = demand.ServiceReferences
				report.DeploymentPlanned = demand.DeploymentPlanned
				report.PrewarmRequested = demand.PrewarmRequested
			}
			for _, entry := range nm.Status.Models {
				if entry.Key == key {
					if report.FullPath == "" && entry.FullPath != "" {
						report.FullPath = entry.FullPath
					}
					if relPath == "" && entry.RelPath != "" {
						relPath = entry.RelPath
					}
				}
			}
			for _, rp := range nm.Spec.RegisteredPaths {
				if rp.Key == key {
					if report.FullPath == "" && rp.Path != "" {
						report.FullPath = rp.Path
					}
					if relPath == "" && rp.Name != "" {
						relPath = rp.Name
					}
				}
			}
		}
	}
	if report.FullPath != "" && relPath == "" {
		if rel, _, inside := s.configuredLocalPath(report.FullPath); inside && rel != "." {
			relPath = filepath.ToSlash(rel)
		} else {
			relPath = filepath.Base(report.FullPath)
		}
	}

	if s.kubeClient != nil {
		pods, err := s.kubeClient.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
			FieldSelector: "spec.nodeName=" + nodeName,
		})
		if err != nil {
			report.PodCheckError = err.Error()
		} else {
			fullLabelKey := labelkey.FullKey(s.cfg.LabelPrefix, key)
			cleanFullPath := ""
			if report.FullPath != "" {
				cleanFullPath = filepath.Clean(report.FullPath)
			}
			for i := range pods.Items {
				pod := &pods.Items[i]
				if pod.Spec.NodeName != nodeName {
					continue
				}
				if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
					continue
				}
				if isModelStoreSystemPod(pod, s.agentNamespace) {
					continue
				}
				if reason := matchPodModelReference(pod, fullLabelKey, cleanFullPath, relPath); reason != "" {
					report.Pods = append(report.Pods, PodReference{
						Namespace: pod.Namespace,
						Name:      pod.Name,
						Phase:     string(pod.Status.Phase),
						Reason:    reason,
					})
				}
			}
			sort.Slice(report.Pods, func(i, j int) bool {
				if report.Pods[i].Namespace != report.Pods[j].Namespace {
					return report.Pods[i].Namespace < report.Pods[j].Namespace
				}
				return report.Pods[i].Name < report.Pods[j].Name
			})
		}
	}

	if len(report.Pods) > report.ServiceReferences {
		report.ServiceReferences = len(report.Pods)
	}
	report.InUse = report.ServiceReferences > 0 || report.DeploymentPlanned
	return report
}

func isModelStoreSystemPod(pod *corev1.Pod, agentNamespace string) bool {
	if pod.Labels["app.kubernetes.io/name"] == "model-store" {
		return true
	}
	if agentNamespace != "" && pod.Namespace == agentNamespace && pod.Labels["app.kubernetes.io/component"] == "agent" {
		return true
	}
	return false
}

func matchPodModelReference(pod *corev1.Pod, fullLabelKey, cleanFullPath, relPath string) string {
	if _, ok := pod.Spec.NodeSelector[fullLabelKey]; ok {
		return "nodeSelector"
	}
	if pod.Spec.Affinity != nil && pod.Spec.Affinity.NodeAffinity != nil {
		if req := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution; req != nil {
			for _, term := range req.NodeSelectorTerms {
				for _, expr := range term.MatchExpressions {
					if expr.Key == fullLabelKey {
						return "nodeAffinity"
					}
				}
			}
		}
	}
	if cleanFullPath == "" {
		return ""
	}
	mountsParent := false
	for _, vol := range pod.Spec.Volumes {
		if vol.HostPath == nil || strings.TrimSpace(vol.HostPath.Path) == "" {
			continue
		}
		hp := filepath.Clean(vol.HostPath.Path)
		if hp == cleanFullPath || strings.HasPrefix(hp, cleanFullPath+string(filepath.Separator)) {
			return "hostPath"
		}
		if hp != "/" && strings.HasPrefix(cleanFullPath, hp+string(filepath.Separator)) {
			mountsParent = true
		}
	}
	if mountsParent && podReferencesPathInContainers(pod, cleanFullPath, relPath) {
		return "hostPath+args"
	}
	return ""
}

func podReferencesPathInContainers(pod *corev1.Pod, cleanFullPath, relPath string) bool {
	containers := append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, c := range containers {
		for _, s := range c.Command {
			if strings.Contains(s, cleanFullPath) || (len(relPath) >= 2 && strings.Contains(s, relPath)) {
				return true
			}
		}
		for _, s := range c.Args {
			if strings.Contains(s, cleanFullPath) || (len(relPath) >= 2 && strings.Contains(s, relPath)) {
				return true
			}
		}
		for _, env := range c.Env {
			if strings.Contains(env.Value, cleanFullPath) || (len(relPath) >= 2 && strings.Contains(env.Value, relPath)) {
				return true
			}
		}
	}
	return false
}

func formatInUseDeleteError(ref ModelReferenceReport) string {
	if len(ref.Pods) > 0 {
		names := make([]string, 0, min(len(ref.Pods), 3))
		for i := 0; i < len(ref.Pods) && i < 3; i++ {
			names = append(names, ref.Pods[i].Namespace+"/"+ref.Pods[i].Name)
		}
		suffix := ""
		if len(ref.Pods) > 3 {
			suffix = fmt.Sprintf(" (+%d more)", len(ref.Pods)-3)
		}
		return fmt.Sprintf(
			"model %s on node %s is referenced by %d active pod(s) (%s%s); stop those services or retry with force=true",
			ref.Key, ref.Node, len(ref.Pods), strings.Join(names, ", "), suffix,
		)
	}
	if ref.DeploymentPlanned {
		return fmt.Sprintf(
			"model %s on node %s has an active deployment plan; cancel deployment or retry with force=true",
			ref.Key, ref.Node,
		)
	}
	return fmt.Sprintf(
		"model %s on node %s is referenced by %d service(s); stop those services or retry with force=true",
		ref.Key, ref.Node, ref.ServiceReferences,
	)
}

// configuredLocalPath uses path components, so /models-other is not inside /models.
func (s *Server) configuredLocalPath(localPath string) (rel, root string, inside bool) {
	for _, dir := range s.cfg.ModelDirs {
		cleanRoot := filepath.Clean(dir)
		candidate, err := filepath.Rel(cleanRoot, filepath.Clean(localPath))
		if err != nil || candidate == ".." || strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
			continue
		}
		if !inside || len(cleanRoot) > len(root) {
			rel, root, inside = candidate, cleanRoot, true
		}
	}
	return
}

func (s *Server) upsertLocalRegistration(ctx context.Context, node *corev1.Node, key, name, localPath string) error {
	res := s.dynClient.Resource(v1alpha1.NodeModelGVR)
	nm, err := res.Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	create := apierrors.IsNotFound(err)
	if create {
		nm = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": "NodeModel",
			"metadata": map[string]any{"name": node.Name},
		}}
		nm.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID}})
	}
	model, err := v1alpha1.NodeModelFromUnstructured(nm)
	if err != nil {
		return err
	}
	for _, entry := range model.Status.Models {
		if entry.Key == key && entry.FullPath != "" && filepath.Clean(entry.FullPath) != localPath {
			return taskConflict{fmt.Sprintf("key %q already refers to %q", key, entry.FullPath)}
		}
		if entry.Key != key && entry.FullPath != "" && filepath.Clean(entry.FullPath) == localPath {
			return taskConflict{fmt.Sprintf("path %q already belongs to %q", localPath, entry.Key)}
		}
	}
	now := metav1.Now()
	registration := v1alpha1.RegisteredLocalPath{Key: key, Name: name, Path: localPath, AddedAt: &now}
	found := false
	for i, rp := range model.Spec.RegisteredPaths {
		if rp.Key == key {
			if filepath.Clean(rp.Path) != localPath {
				return taskConflict{fmt.Sprintf("key %q is already registered at %q", key, rp.Path)}
			}
			model.Spec.RegisteredPaths[i] = registration
			found = true
			break
		}
		if filepath.Clean(rp.Path) == localPath {
			return taskConflict{fmt.Sprintf("path %q is already registered as %q", localPath, rp.Key)}
		}
	}
	if !found {
		model.Spec.RegisteredPaths = append(model.Spec.RegisteredPaths, registration)
	}
	converted, err := model.ToUnstructured()
	if err != nil {
		return err
	}
	nm.Object["spec"] = converted.Object["spec"]
	if create {
		_, err = res.Create(ctx, nm, metav1.CreateOptions{})
	} else {
		_, err = res.Update(ctx, nm, metav1.UpdateOptions{})
	}
	return err
}

func (s *Server) upsertModelSource(ctx context.Context, key, uri, revision, targetDir, subdir string, sizeBytes int64) error {
	crName := toCRName(key)
	spec := map[string]any{
		"labelKey":     key,
		"uri":          uri,
		"targetDir":    targetDir,
		"targetSubdir": subdir,
	}
	if revision != "" {
		spec["revision"] = revision
	}
	if sizeBytes > 0 {
		spec["sizeBytes"] = sizeBytes
	}

	res := s.dynClient.Resource(v1alpha1.ModelSourceGVR)
	existing, err := res.Get(ctx, crName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		// Older servers normalized keys without a hash. Reuse that resource
		// only when it belongs to this key, avoiding duplicate source entries.
		if legacyName := legacyCRName(key); legacyName != crName {
			legacy, legacyErr := res.Get(ctx, legacyName, metav1.GetOptions{})
			if legacyErr != nil && !apierrors.IsNotFound(legacyErr) {
				return legacyErr
			}
			if legacyErr == nil {
				legacyKey, _, readErr := unstructured.NestedString(legacy.Object, "spec", "labelKey")
				if readErr != nil {
					return fmt.Errorf("read legacy ModelSource labelKey: %w", readErr)
				}
				if legacyKey == key {
					existing = legacy
				}
			}
		}
	}
	if existing == nil {
		u := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": v1alpha1.SchemeGroupVersion.String(),
				"kind":       v1alpha1.ModelSourceGVK.Kind,
				"metadata": map[string]any{
					"name": crName,
				},
				"spec": spec,
			},
		}
		_, createErr := res.Create(ctx, u, metav1.CreateOptions{})
		return createErr
	}

	existingKey, _, err := unstructured.NestedString(existing.Object, "spec", "labelKey")
	if err != nil {
		return fmt.Errorf("read existing ModelSource labelKey: %w", err)
	}
	if existingKey != key {
		return fmt.Errorf("ModelSource %q has labelKey %q, expected %q", existing.GetName(), existingKey, key)
	}
	// A source is shared across nodes. Changing it would silently retarget
	// existing tasks and inventory for the same key.
	for _, field := range []string{"uri", "revision", "targetDir", "targetSubdir"} {
		old, _, err := unstructured.NestedString(existing.Object, "spec", field)
		if err != nil {
			return err
		}
		wanted, _ := spec[field].(string)
		if old != wanted {
			return taskConflict{fmt.Sprintf("ModelSource key %q already uses a different %s", key, field)}
		}
	}
	for _, field := range []string{"authSecretRef", "allowPatterns", "ignorePatterns"} {
		value, found, err := unstructured.NestedFieldCopy(existing.Object, "spec", field)
		if err != nil {
			return fmt.Errorf("read existing ModelSource %s: %w", field, err)
		}
		if found {
			spec[field] = value
		}
	}
	existing.Object["spec"] = spec
	_, updErr := res.Update(ctx, existing, metav1.UpdateOptions{})
	return updErr
}

func (s *Server) removeNodeLabel(ctx context.Context, nodeName, fullKey string) error {
	node, err := s.kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, exists := node.Labels[fullKey]; !exists {
		return nil
	}
	payload, err := json.Marshal([]map[string]any{
		{"op": "remove", "path": "/metadata/labels/" + escapeJSONPointer(fullKey)},
	})
	if err != nil {
		return err
	}
	_, err = s.kubeClient.CoreV1().Nodes().Patch(ctx, nodeName, types.JSONPatchType, payload, metav1.PatchOptions{})
	return err
}

func (s *Server) listNodeModels(ctx context.Context) map[string]*v1alpha1.NodeModel {
	out := make(map[string]*v1alpha1.NodeModel)
	if s.dynClient == nil {
		return out
	}
	list, err := s.dynClient.Resource(v1alpha1.NodeModelGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return out
	}
	for i := range list.Items {
		nm, decErr := v1alpha1.NodeModelFromUnstructured(&list.Items[i])
		if decErr == nil {
			out[nm.Name] = nm
		}
	}
	return out
}

func (s *Server) listModelSources(ctx context.Context) map[string]*v1alpha1.ModelSource {
	out := make(map[string]*v1alpha1.ModelSource)
	if s.dynClient == nil {
		return out
	}
	list, err := s.dynClient.Resource(v1alpha1.ModelSourceGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return out
	}
	for i := range list.Items {
		ms, decErr := v1alpha1.ModelSourceFromUnstructured(&list.Items[i])
		if decErr != nil {
			continue
		}
		k := ms.Spec.LabelKey
		if k == "" {
			k = labelkey.Encode(firstNonEmpty(ms.Spec.TargetSubdir, ms.Name))
		}
		out[k] = ms
	}
	return out
}

func buildSourceURI(source, repo, rawURI string) (string, error) {
	if strings.TrimSpace(rawURI) != "" {
		return strings.TrimSpace(rawURI), nil
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", fmt.Errorf("repo or uri is required")
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "modelscope", "ms":
		return "ms://" + strings.TrimPrefix(repo, "/"), nil
	case "huggingface", "hf":
		return "hf://" + strings.TrimPrefix(repo, "/"), nil
	case "stage":
		if !strings.HasPrefix(repo, "/") {
			return "", fmt.Errorf("stage source path %q must be an absolute path", repo)
		}
		return "stage://" + repo, nil
	case "s3":
		return "s3://" + strings.TrimPrefix(repo, "s3://"), nil
	default:
		return "", fmt.Errorf("unsupported source %q (supported: modelscope, huggingface, stage, s3)", source)
	}
}

func defaultSubdirFromURI(uri string) string {
	trimmed := strings.TrimRight(uri, "/")
	for _, pref := range []string{"ms://", "hf://"} {
		if strings.HasPrefix(trimmed, pref) {
			rel := strings.Trim(strings.TrimPrefix(trimmed, pref), "/")
			parts := strings.Split(rel, "/")
			if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
				return parts[0] + "/" + parts[1]
			}
			return path.Base(rel)
		}
	}
	for _, pref := range []string{"stage://", "s3://"} {
		trimmed = strings.TrimPrefix(trimmed, pref)
	}
	return path.Base(trimmed)
}

func formatSource(raw string, ms *v1alpha1.ModelSource) (display string, sourceType string) {
	uri := strings.TrimSpace(raw)
	if (uri == "" || uri == "local") && ms != nil && ms.Spec.URI != "" {
		uri = ms.Spec.URI
	}
	switch {
	case uri == "local-registered":
		return "Local (手动添加)", "local-registered"
	case strings.HasPrefix(uri, "ms://"):
		return "ModelScope/" + strings.TrimPrefix(uri, "ms://"), "modelscope"
	case strings.HasPrefix(uri, "hf://"):
		return "HuggingFace/" + strings.TrimPrefix(uri, "hf://"), "huggingface"
	case strings.HasPrefix(uri, "stage://"):
		return "Stage/" + strings.TrimPrefix(uri, "stage://"), "stage"
	case strings.HasPrefix(uri, "s3://"):
		return "S3/" + strings.TrimPrefix(uri, "s3://"), "s3"
	case uri == "" || uri == "local":
		return "Local", "local"
	default:
		return uri, "other"
	}
}

func isNodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

type agentHealth struct {
	ready   bool
	status  string
	message string
}

func detectPodNamespace() string {
	if ns := strings.TrimSpace(os.Getenv("POD_NAMESPACE")); ns != "" {
		return ns
	}
	if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			return ns
		}
	}
	return ""
}

func (s *Server) findAgentPod(ctx context.Context, nodeName string) (*corev1.Pod, error) {
	selectors := []string{}
	if s.agentSelector != "" {
		selectors = append(selectors, s.agentSelector)
	} else {
		selectors = append(selectors, "app.kubernetes.io/component=agent", "app.kubernetes.io/name=model-store")
	}

	var pods []corev1.Pod
	for _, sel := range selectors {
		list, err := s.kubeClient.CoreV1().Pods(s.agentNamespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			return nil, err
		}
		if len(list.Items) > 0 {
			pods = list.Items
			break
		}
	}

	var chosen *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.NodeName != nodeName {
			continue
		}
		if chosen == nil {
			chosen = pod
			continue
		}
		curHealth := evaluateAgentPod(chosen)
		nextHealth := evaluateAgentPod(pod)
		if !curHealth.ready && nextHealth.ready {
			chosen = pod
		} else if !curHealth.ready && !nextHealth.ready && chosen.DeletionTimestamp != nil && pod.DeletionTimestamp == nil {
			chosen = pod
		}
	}
	return chosen, nil
}

func selectAgentContainer(pod *corev1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name == "agent" || strings.Contains(c.Name, "agent") {
			return c.Name
		}
	}
	if len(pod.Spec.Containers) > 0 {
		return pod.Spec.Containers[0].Name
	}
	return ""
}

func (s *Server) inspectAgentPods(ctx context.Context) (map[string]agentHealth, bool) {
	if s.kubeClient == nil || s.agentNamespace == "" {
		return nil, false
	}
	selectors := []string{}
	if s.agentSelector != "" {
		selectors = append(selectors, s.agentSelector)
	} else {
		selectors = append(selectors, "app.kubernetes.io/component=agent", "app.kubernetes.io/name=model-store")
	}

	var pods []corev1.Pod
	for _, sel := range selectors {
		list, err := s.kubeClient.CoreV1().Pods(s.agentNamespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			s.logger.Debug("unable to list model-store agent pods", "namespace", s.agentNamespace, "selector", sel, "err", err)
			return nil, false
		}
		if len(list.Items) > 0 {
			pods = list.Items
			break
		}
	}

	byNode := make(map[string]agentHealth, len(pods))
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.NodeName == "" {
			continue
		}
		health := evaluateAgentPod(pod)
		if existing, exists := byNode[pod.Spec.NodeName]; exists {
			if existing.ready && !health.ready {
				continue
			}
			if !existing.ready && !health.ready && pod.DeletionTimestamp != nil {
				continue
			}
		}
		byNode[pod.Spec.NodeName] = health
	}
	return byNode, true
}

func evaluateAgentPod(pod *corev1.Pod) agentHealth {
	if pod.DeletionTimestamp != nil {
		return agentHealth{ready: false, status: "Terminating", message: "agent pod is terminating"}
	}
	if pod.Status.Phase == corev1.PodRunning {
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return agentHealth{ready: true, status: "Ready"}
			}
		}
	}
	for _, cs := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			return agentHealth{
				ready:   false,
				status:  cs.State.Waiting.Reason,
				message: strings.TrimSpace(cs.State.Waiting.Message),
			}
		}
		if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" && cs.State.Terminated.ExitCode != 0 {
			return agentHealth{
				ready:   false,
				status:  cs.State.Terminated.Reason,
				message: strings.TrimSpace(cs.State.Terminated.Message),
			}
		}
	}
	for _, cond := range pod.Status.Conditions {
		if (cond.Type == corev1.PodReady || cond.Type == corev1.PodScheduled) && cond.Status == corev1.ConditionFalse {
			return agentHealth{
				ready:   false,
				status:  firstNonEmpty(cond.Reason, string(pod.Status.Phase), "NotReady"),
				message: strings.TrimSpace(cond.Message),
			}
		}
	}
	return agentHealth{
		ready:   false,
		status:  firstNonEmpty(string(pod.Status.Phase), "NotReady"),
		message: strings.TrimSpace(pod.Status.Message),
	}
}

func (s *Server) ensureTargetAgentsReady(ctx context.Context, targetNodes []string) error {
	agentByNode, checked := s.inspectAgentPods(ctx)
	if !checked {
		return nil
	}
	for _, nodeName := range targetNodes {
		health, ok := agentByNode[nodeName]
		if !ok {
			return fmt.Errorf("target node %q model-store agent is not ready (Missing): no model-store agent pod scheduled on this node", nodeName)
		}
		if !health.ready {
			if health.message != "" {
				return fmt.Errorf("target node %q model-store agent is not ready (%s): %s", nodeName, health.status, health.message)
			}
			return fmt.Errorf("target node %q model-store agent is not ready (%s)", nodeName, health.status)
		}
	}
	return nil
}

func detectGPUProduct(labels map[string]string) string {
	for _, k := range []string{
		"nvidia.com/gpu.product",
		"accelerator/huawei-ascend910",
		"volcano.sh/npu-name",
		"amd.com/gpu.device-id",
		"cambricon.com/mlu.product",
	} {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return ""
}

func detectGPUCount(alloc corev1.ResourceList) string {
	for _, res := range []corev1.ResourceName{
		"nvidia.com/gpu",
		"huawei.com/Ascend910",
		"volcano.sh/Ascend910B4-1",
		"amd.com/gpu",
	} {
		if q, ok := alloc[res]; ok && !q.IsZero() {
			return q.String()
		}
	}
	return ""
}

func toCRName(key string) string {
	if len(key) <= 63 && len(validation.IsDNS1123Subdomain(key)) == 0 {
		return key
	}
	// Changed or truncated keys need a suffix so normalization cannot alias
	// distinct label keys such as Qwen, qwen and qwen_32b, qwen-32b.
	parts := strings.FieldsFunc(strings.ToLower(key), func(c rune) bool {
		return !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9')
	})
	out := strings.Join(parts, "-")
	if len(out) > 54 {
		out = strings.TrimRight(out[:54], "-")
	}
	if out == "" {
		out = "model"
	}
	digest := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s-%x", out, digest[:4])
}

// legacyCRName reproduces names written before collision-resistant naming.
func legacyCRName(key string) string {
	s := strings.ToLower(key)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-.")
	}
	if out == "" {
		return "model"
	}
	return out
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (s *Server) resolveExpectedBytes(ctx context.Context, uri string) int64 {
	if s.hub == nil {
		return 0
	}
	var source, repo string
	switch {
	case strings.HasPrefix(uri, "ms://"):
		source = "modelscope"
		repo = strings.TrimPrefix(uri, "ms://")
	case strings.HasPrefix(uri, "hf://"):
		source = "huggingface"
		repo = strings.TrimPrefix(uri, "hf://")
	default:
		return 0
	}
	sizeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	total, err := s.hub.FetchRepoSize(sizeCtx, source, repo)
	if err != nil || total <= 0 {
		return 0
	}
	return total
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func escapeJSONPointer(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	s = strings.ReplaceAll(s, "/", "~1")
	return s
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// loadRecipeCatalogs uses the resolver's models/source index schema and index-v2
// preference. Catalog outages do not prevent listing local files; a previous
// successful index remains usable while refreshes are retried every five minutes.
func (s *Server) loadRecipeCatalogs(ctx context.Context) []recipeCandidate {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	if s.catalogCache == nil {
		s.catalogCache = make(map[string]recipeCatalogCache)
	}
	var recipes []recipeCandidate
	for _, catalog := range s.cfg.Catalogs {
		cached, ok := s.catalogCache[catalog.URL]
		if !ok || time.Since(cached.checkedAt) >= 5*time.Minute {
			urls := []string{catalog.URL}
			remote := strings.HasPrefix(catalog.URL, "http://") || strings.HasPrefix(catalog.URL, "https://")
			if remote && !strings.HasSuffix(catalog.URL, ".json") {
				base := strings.TrimRight(catalog.URL, "/")
				urls = []string{base + "/index-v2.json", base + "/index.json"}
			} else if !remote {
				local := strings.TrimPrefix(catalog.URL, "file://")
				urls = []string{local}
				if info, err := os.Stat(local); err == nil && info.IsDir() {
					urls = []string{filepath.Join(local, "index-v2.json"), filepath.Join(local, "index.json")}
				}
			}
			var loadErr error
			for _, url := range urls {
				var data []byte
				if remote {
					var req *http.Request
					req, loadErr = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
					if loadErr == nil {
						client := &http.Client{Timeout: 5 * time.Second}
						var resp *http.Response
						resp, loadErr = client.Do(req)
						if loadErr == nil {
							if resp.StatusCode == http.StatusOK {
								data, loadErr = io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
							} else {
								loadErr = fmt.Errorf("catalog HTTP %d", resp.StatusCode)
							}
							resp.Body.Close()
						}
					}
				} else {
					data, loadErr = os.ReadFile(url)
				}
				if loadErr != nil {
					continue
				}
				var doc struct {
					Models []recipeCatalogModel `json:"models"`
				}
				loadErr = json.Unmarshal(data, &doc)
				if loadErr != nil {
					continue
				}
				cached.models = doc.Models
				break
			}
			if loadErr != nil {
				s.logger.Warn("recipe catalog unavailable", "catalog", catalog.Name, "error", loadErr)
			}
			cached.checkedAt = time.Now()
			s.catalogCache[catalog.URL] = cached
		}
		for _, model := range cached.models {
			if strings.TrimSpace(model.Name) == "" {
				continue
			}
			recipes = append(recipes, recipeCandidate{
				ref: RecipeRef{
					Catalog:      catalog.Name,
					Model:        model.Name,
					DisplayName:  model.DisplayName,
					VariantCount: len(model.Variants),
				},
				model: model,
			})
		}
	}
	return recipes
}

func normalizeRecipeValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimPrefix(strings.TrimPrefix(value, "ms://"), "hf://")
	return labelkey.CleanRelPath(value)
}

func matchRecipe(recipes []recipeCandidate, values ...string) *RecipeRef {
	for _, recipe := range recipes {
		hf := normalizeRecipeValue(recipe.model.Source.HF)
		candidates := []string{hf, normalizeRecipeValue(recipe.model.Source.MS), normalizeRecipeValue(recipe.model.Name)}
		if hf != "" {
			candidates = append(candidates, path.Base(hf))
		}
		for _, value := range values {
			value = normalizeRecipeValue(value)
			if value == "" {
				continue
			}
			for _, candidate := range candidates {
				if candidate != "" && value == candidate {
					ref := recipe.ref
					return &ref
				}
			}
		}
	}
	return nil
}
