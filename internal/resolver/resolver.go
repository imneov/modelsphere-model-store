package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

// ResolvedSource is the fully normalized download specification for a model key.
type ResolvedSource struct {
	Key            string
	URI            string
	Revision       string
	TargetDir      string // Always validated to be one of cfg.ModelDirs
	TargetSubdir   string // Safe relative path inside TargetDir
	SizeBytes      int64
	AuthToken      string
	AllowPatterns  []string
	IgnorePatterns []string
	ResolvedFrom   string // "modelsource-cr", "config", or "catalog:<name>"
}

// Resolver maps a node label key (e.g. "qwen32") to a ResolvedSource.
type Resolver interface {
	Resolve(ctx context.Context, key string) (*ResolvedSource, error)
}

// ChainResolver checks ModelSource CRs -> ConfigMap static sources -> model-catalog.
type ChainResolver struct {
	cfg            *config.Config
	dynClient      dynamic.Interface
	kubeClient     kubernetes.Interface
	defaultNS      string
	httpClient     *http.Client
	catalogCacheMu sync.Mutex
	catalogCache   map[string]cachedCatalog
	catalogTTL     time.Duration
}

type cachedCatalog struct {
	fetchedAt time.Time
	models    []catalogModel
}

type catalogIndexDoc struct {
	Models []catalogModel `json:"models"`
}

type catalogModel struct {
	Name   string `json:"name"`
	Source struct {
		HF       string `json:"hf"`
		MS       string `json:"ms"`
		Revision string `json:"revision"`
		SizeGiB  int64  `json:"sizeGiB"`
	} `json:"source"`
}

func NewChainResolver(cfg *config.Config, dynClient dynamic.Interface, kubeClient kubernetes.Interface, defaultNamespace string) *ChainResolver {
	return &ChainResolver{
		cfg:          cfg,
		dynClient:    dynClient,
		kubeClient:   kubeClient,
		defaultNS:    defaultNamespace,
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		catalogCache: make(map[string]cachedCatalog),
		catalogTTL:   5 * time.Minute,
	}
}

func (r *ChainResolver) Resolve(ctx context.Context, key string) (*ResolvedSource, error) {
	if key == "" {
		return nil, fmt.Errorf("empty model key")
	}

	// 1. ModelSource CRs (highest priority, dynamic, decoupled from node lifecycle).
	if r.dynClient != nil {
		if src, err := r.resolveFromCR(ctx, key); err != nil {
			return nil, err
		} else if src != nil {
			return r.finalize(ctx, key, src, nil)
		}
	}

	// 2. Static sources in ConfigMap.
	for _, s := range r.cfg.Sources {
		if matchesStaticSource(key, s) {
			subdir := s.TargetSubdir
			if subdir == "" {
				subdir = key
			}
			src := &ResolvedSource{
				Key:            key,
				URI:            s.URI,
				Revision:       s.Revision,
				TargetDir:      s.TargetDir,
				TargetSubdir:   subdir,
				SizeBytes:      s.SizeBytes,
				AllowPatterns:  s.AllowPatterns,
				IgnorePatterns: s.IgnorePatterns,
				ResolvedFrom:   "config",
			}
			return r.finalize(ctx, key, src, nil)
		}
	}

	// 3. ModelSphere model-catalog endpoints/files.
	for _, cat := range r.cfg.Catalogs {
		models, err := r.loadCatalog(ctx, cat.URL)
		if err != nil {
			continue
		}
		for _, m := range models {
			if src := matchCatalogModel(key, m, r.cfg.DefaultCatalogScheme, cat.Name); src != nil {
				return r.finalize(ctx, key, src, nil)
			}
		}
	}

	return nil, fmt.Errorf("no model source found for key %q (checked ModelSource CR, config sources, and catalogs)", key)
}

// ResolveSourceRef resolves one explicit ModelSource by name, without fallbacks.
func (r *ChainResolver) ResolveSourceRef(ctx context.Context, key, sourceRef string) (*ResolvedSource, error) {
	if r.dynClient == nil {
		return nil, fmt.Errorf("cannot resolve ModelSource %q without a Kubernetes client", sourceRef)
	}
	u, err := r.dynClient.Resource(v1alpha1.ModelSourceGVR).Get(ctx, sourceRef, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get ModelSource %q: %w", sourceRef, err)
	}
	ms, err := v1alpha1.ModelSourceFromUnstructured(u)
	if err != nil {
		return nil, err
	}
	if !matchesModelSourceCR(key, ms) {
		return nil, fmt.Errorf("ModelSource %q does not match model key %q", sourceRef, key)
	}
	return r.fromModelSourceCR(ctx, key, ms)
}

func (r *ChainResolver) resolveFromCR(ctx context.Context, key string) (*ResolvedSource, error) {
	// Fast path: direct get by metadata.name == key.
	if u, err := r.dynClient.Resource(v1alpha1.ModelSourceGVR).Get(ctx, key, metav1.GetOptions{}); err == nil {
		ms, decErr := v1alpha1.ModelSourceFromUnstructured(u)
		if decErr != nil {
			return nil, decErr
		}
		return r.fromModelSourceCR(ctx, key, ms)
	}

	// Fallback: list and match spec.labelKey or encoded targetSubdir.
	list, err := r.dynClient.Resource(v1alpha1.ModelSourceGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		// If CRD is not installed yet, gracefully fall through to config/catalog.
		return nil, nil
	}
	for i := range list.Items {
		ms, decErr := v1alpha1.ModelSourceFromUnstructured(&list.Items[i])
		if decErr != nil {
			continue
		}
		if matchesModelSourceCR(key, ms) {
			return r.fromModelSourceCR(ctx, key, ms)
		}
	}
	return nil, nil
}

func (r *ChainResolver) fromModelSourceCR(ctx context.Context, key string, ms *v1alpha1.ModelSource) (*ResolvedSource, error) {
	subdir := ms.Spec.TargetSubdir
	if subdir == "" {
		subdir = ms.Name
	}
	src := &ResolvedSource{
		Key:            key,
		URI:            ms.Spec.URI,
		Revision:       ms.Spec.Revision,
		TargetDir:      ms.Spec.TargetDir,
		TargetSubdir:   subdir,
		SizeBytes:      ms.Spec.SizeBytes,
		AllowPatterns:  ms.Spec.AllowPatterns,
		IgnorePatterns: ms.Spec.IgnorePatterns,
		ResolvedFrom:   "modelsource-cr:" + ms.Name,
	}
	return r.finalize(ctx, key, src, ms.Spec.AuthSecretRef)
}

func (r *ChainResolver) finalize(ctx context.Context, key string, src *ResolvedSource, authRef *v1alpha1.AuthSecretRef) (*ResolvedSource, error) {
	if strings.TrimSpace(src.URI) == "" {
		return nil, fmt.Errorf("resolved source for %q has empty URI", key)
	}

	// Always validate TargetDir against user-configured modelDirs so staging and
	// downloads NEVER fall back to container rootfs or unmounted disks.
	if strings.TrimSpace(src.TargetDir) == "" {
		src.TargetDir = r.cfg.ModelDirs[0]
	} else {
		src.TargetDir = filepath.Clean(src.TargetDir)
		if !r.cfg.IsConfiguredModelDir(src.TargetDir) {
			return nil, fmt.Errorf("targetDir %q for %q is not in configured modelDirs %v", src.TargetDir, key, r.cfg.ModelDirs)
		}
	}

	// Validate segments before cleaning, which would otherwise hide dot paths.
	for _, segment := range strings.Split(filepath.ToSlash(strings.TrimSpace(src.TargetSubdir)), "/") {
		if strings.HasPrefix(segment, ".") || segment == "lost+found" {
			return nil, fmt.Errorf("invalid targetSubdir %q for %q: ignored path segment %q", src.TargetSubdir, key, segment)
		}
	}
	cleanSub := labelkey.CleanRelPath(src.TargetSubdir)
	if cleanSub == "" || strings.HasPrefix(cleanSub, "..") || strings.Contains(cleanSub, "/../") || strings.HasPrefix(cleanSub, ".") {
		return nil, fmt.Errorf("invalid targetSubdir %q for %q", src.TargetSubdir, key)
	}
	if len(strings.Split(cleanSub, "/")) > r.cfg.MaxDepth {
		return nil, fmt.Errorf("targetSubdir %q for %q exceeds maxDepth %d", src.TargetSubdir, key, r.cfg.MaxDepth)
	}
	// Ensure the encoded label key of the chosen subdir actually matches the requested key,
	// or otherwise the post-rename scan would emit a different label key than requested.
	if encoded := labelkey.Encode(cleanSub); encoded != key {
		return nil, fmt.Errorf("targetSubdir %q encodes to label key %q, which does not match requested key %q", cleanSub, encoded, key)
	}
	src.TargetSubdir = cleanSub

	if authRef != nil && authRef.Name != "" && r.kubeClient != nil {
		ns := strings.TrimSpace(authRef.Namespace)
		if ns == "" {
			ns = r.defaultNS
		} else if r.defaultNS != "" && ns != r.defaultNS {
			return nil, fmt.Errorf("authSecretRef namespace %q is not allowed (must be empty or %q)", ns, r.defaultNS)
		}
		tokenKey := authRef.TokenKey
		if tokenKey == "" {
			tokenKey = "token"
		}
		secret, err := r.kubeClient.CoreV1().Secrets(ns).Get(ctx, authRef.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("read auth secret %s/%s: %w", ns, authRef.Name, err)
		}
		if tok, ok := secret.Data[tokenKey]; ok {
			src.AuthToken = strings.TrimSpace(string(tok))
		}
	}
	return src, nil
}

func matchesModelSourceCR(key string, ms *v1alpha1.ModelSource) bool {
	if ms.Name == key || ms.Spec.LabelKey == key {
		return true
	}
	if ms.Spec.TargetSubdir != "" && labelkey.Encode(ms.Spec.TargetSubdir) == key {
		return true
	}
	return labelkey.Encode(ms.Name) == key
}

func matchesStaticSource(key string, s config.StaticSource) bool {
	if s.Key == key {
		return true
	}
	if s.TargetSubdir != "" && labelkey.Encode(s.TargetSubdir) == key {
		return true
	}
	return false
}

func matchCatalogModel(key string, m catalogModel, defaultScheme, catName string) *ResolvedSource {
	// Determine candidate subdir names that could match the requested label key:
	// 1) repo basename (matching swiss default pathTemplate: /mnt/disk0/models/{{name}})
	// 2) catalog model name
	// 3) full org/repo path
	repo := strings.TrimSpace(m.Source.MS)
	scheme := "ms"
	if repo == "" {
		repo = strings.TrimSpace(m.Source.HF)
		scheme = strings.ToLower(defaultScheme)
		if scheme == "" {
			scheme = "hf"
		}
	}
	if repo == "" {
		return nil
	}

	repoBase := path.Base(repo)
	candidates := []string{repoBase, m.Name, repo}
	matchedSubdir := ""
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if labelkey.Encode(cand) == key {
			matchedSubdir = cand
			break
		}
	}
	if matchedSubdir == "" {
		return nil
	}

	var sizeBytes int64
	if m.Source.SizeGiB > 0 {
		sizeBytes = m.Source.SizeGiB * 1024 * 1024 * 1024
	}

	from := "catalog"
	if catName != "" {
		from = "catalog:" + catName
	}

	return &ResolvedSource{
		Key:          key,
		URI:          scheme + "://" + repo,
		Revision:     m.Source.Revision,
		TargetSubdir: matchedSubdir,
		SizeBytes:    sizeBytes,
		ResolvedFrom: from,
	}
}

func (r *ChainResolver) loadCatalog(ctx context.Context, rawURL string) ([]catalogModel, error) {
	r.catalogCacheMu.Lock()
	if c, ok := r.catalogCache[rawURL]; ok && time.Since(c.fetchedAt) < r.catalogTTL {
		r.catalogCacheMu.Unlock()
		return c.models, nil
	}
	r.catalogCacheMu.Unlock()

	var data []byte
	var err error
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		urls := candidateIndexURLs(rawURL)
		for _, u := range urls {
			data, err = r.fetchHTTP(ctx, u)
			if err == nil {
				break
			}
		}
	} else {
		p := strings.TrimPrefix(rawURL, "file://")
		info, statErr := os.Stat(p)
		if statErr == nil && info.IsDir() {
			for _, fname := range []string{"index-v2.json", "index.json"} {
				data, err = os.ReadFile(filepath.Join(p, fname))
				if err == nil {
					break
				}
			}
		} else {
			data, err = os.ReadFile(p)
		}
	}
	if err != nil {
		return nil, err
	}

	var doc catalogIndexDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("decode catalog index %q: %w", rawURL, err)
	}

	r.catalogCacheMu.Lock()
	r.catalogCache[rawURL] = cachedCatalog{fetchedAt: time.Now(), models: doc.Models}
	r.catalogCacheMu.Unlock()
	return doc.Models, nil
}

func candidateIndexURLs(base string) []string {
	if strings.HasSuffix(base, ".json") {
		return []string{base}
	}
	trimmed := strings.TrimRight(base, "/")
	return []string{trimmed + "/index-v2.json", trimmed + "/index.json"}
}

func (r *ChainResolver) fetchHTTP(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog HTTP %d from %s", resp.StatusCode, url)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
}
