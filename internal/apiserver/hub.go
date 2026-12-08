package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// HubModel represents one search hit from ModelScope, HuggingFace, or ModelSphere Catalog.
type HubModel struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Source      string   `json:"source"` // "modelscope" | "huggingface" | "catalog"
	Description string   `json:"description,omitempty"`
	Architecture string  `json:"architecture,omitempty"`
	Task        string   `json:"task,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Likes       int64    `json:"likes"`
	Downloads   int64    `json:"downloads"`
	UpdatedAt   string   `json:"updatedAt,omitempty"`
	SizeBytes   int64    `json:"sizeBytes,omitempty"`
	URL         string   `json:"url,omitempty"`
}

// HubSearchResponse is returned by GET /api/v1/hub/search.
type HubSearchResponse struct {
	Source   string     `json:"source"`
	Page     int        `json:"page"`
	PageSize int        `json:"pageSize"`
	Total    int        `json:"total"`
	Items    []HubModel `json:"items"`
}

// HubReadmeResponse is returned by GET /api/v1/hub/readme.
type HubReadmeResponse struct {
	Source       string   `json:"source"`
	Repo         string   `json:"repo"`
	URL          string   `json:"url"`
	Architecture string   `json:"architecture,omitempty"`
	Task         string   `json:"task,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	Readme       string   `json:"readme"`
}

// HubClient queries upstream model hubs (ModelScope / HuggingFace) server-side
// so the Console browser never encounters CORS blocks.
type HubClient struct {
	httpClient         *http.Client
	modelScopeEndpoint string
	hfEndpoint         string
}

func NewHubClient() *HubClient {
	return &HubClient{
		httpClient:         &http.Client{Timeout: 12 * time.Second},
		modelScopeEndpoint: "https://modelscope.cn",
		hfEndpoint:         "https://huggingface.co",
	}
}

func (c *HubClient) Search(ctx context.Context, source, query, sortBy, quant string, page, pageSize int) (*HubSearchResponse, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 50 {
		pageSize = 20
	}
	q := strings.TrimSpace(query)
	if quant != "" && !strings.EqualFold(quant, "all") {
		if q == "" {
			q = quant
		} else if !strings.Contains(strings.ToLower(q), strings.ToLower(quant)) {
			q = q + " " + quant
		}
	}

	switch strings.ToLower(strings.TrimSpace(source)) {
	case "modelscope", "ms":
		return c.searchModelScope(ctx, q, sortBy, page, pageSize)
	case "huggingface", "hf":
		return c.searchHuggingFace(ctx, q, sortBy, page, pageSize)
	default:
		return nil, fmt.Errorf("unsupported hub source %q", source)
	}
}

func (c *HubClient) searchModelScope(ctx context.Context, query, sortBy string, page, pageSize int) (*HubSearchResponse, error) {
	sortField := "Default"
	switch strings.ToLower(sortBy) {
	case "downloads":
		sortField = "Downloads"
	case "likes":
		sortField = "Stars"
	case "updated":
		sortField = "GmtModified"
	}

	bodyPayload := map[string]any{
		"PageSize":       pageSize,
		"PageNumber":     page,
		"SortCriterion":  sortField,
		"SingleCriterion": []any{},
	}
	if query != "" {
		bodyPayload["Name"] = query
	}
	rawBody, _ := json.Marshal(bodyPayload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.modelScopeEndpoint+"/api/v1/dolphin/models", strings.NewReader(string(rawBody)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "modelsphere-model-store/0.1")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("modelscope search request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("modelscope search returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Data struct {
			Model struct {
				TotalCount int `json:"TotalCount"`
				Models     []struct {
					Path         string   `json:"Path"`
					Name         string   `json:"Name"`
					ChineseName  string   `json:"ChineseName"`
					Description  string   `json:"Description"`
					Stars        int64    `json:"Stars"`
					Downloads    int64    `json:"Downloads"`
					LastUpdated  int64    `json:"LastUpdatedTime"`
					Tasks        []struct {
						Name string `json:"Name"`
					} `json:"Tasks"`
					Tags []string `json:"Tags"`
				} `json:"Models"`
			} `json:"Model"`
		} `json:"Data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode modelscope search: %w", err)
	}

	items := make([]HubModel, 0, len(parsed.Data.Model.Models))
	for _, m := range parsed.Data.Model.Models {
		id := strings.Trim(path.Join(m.Path, m.Name), "/")
		if id == "" {
			continue
		}
		task := ""
		if len(m.Tasks) > 0 {
			task = m.Tasks[0].Name
		}
		updated := ""
		if m.LastUpdated > 0 {
			updated = time.Unix(m.LastUpdated, 0).UTC().Format(time.RFC3339)
		}
		items = append(items, HubModel{
			ID:          id,
			Name:        m.Name,
			Source:      "modelscope",
			Description: m.Description,
			Task:        task,
			Tags:        m.Tags,
			Likes:       m.Stars,
			Downloads:   m.Downloads,
			UpdatedAt:   updated,
			URL:         c.modelScopeEndpoint + "/models/" + id,
		})
	}

	return &HubSearchResponse{
		Source:   "modelscope",
		Page:     page,
		PageSize: pageSize,
		Total:    parsed.Data.Model.TotalCount,
		Items:    items,
	}, nil
}

func (c *HubClient) searchHuggingFace(ctx context.Context, query, sortBy string, page, pageSize int) (*HubSearchResponse, error) {
	hfSort := "trendingScore"
	switch strings.ToLower(sortBy) {
	case "downloads":
		hfSort = "downloads"
	case "likes":
		hfSort = "likes"
	case "updated":
		hfSort = "lastModified"
	}

	q := url.Values{}
	if query != "" {
		q.Set("search", query)
	}
	q.Set("sort", hfSort)
	q.Set("direction", "-1")
	q.Set("limit", fmt.Sprintf("%d", pageSize))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.hfEndpoint+"/api/models?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "modelsphere-model-store/0.1")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("huggingface search request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("huggingface search returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		ID           string   `json:"id"`
		ModelID      string   `json:"modelId"`
		PipelineTag  string   `json:"pipeline_tag"`
		Tags         []string `json:"tags"`
		Likes        int64    `json:"likes"`
		Downloads    int64    `json:"downloads"`
		LastModified string   `json:"lastModified"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode huggingface search: %w", err)
	}

	items := make([]HubModel, 0, len(raw))
	for _, m := range raw {
		id := m.ID
		if id == "" {
			id = m.ModelID
		}
		if id == "" {
			continue
		}
		items = append(items, HubModel{
			ID:        id,
			Name:      path.Base(id),
			Source:    "huggingface",
			Task:      m.PipelineTag,
			Tags:      m.Tags,
			Likes:     m.Likes,
			Downloads: m.Downloads,
			UpdatedAt: m.LastModified,
			URL:       c.hfEndpoint + "/" + id,
		})
	}

	return &HubSearchResponse{
		Source:   "huggingface",
		Page:     page,
		PageSize: pageSize,
		Total:    len(items),
		Items:    items,
	}, nil
}

func (c *HubClient) FetchReadme(ctx context.Context, source, repo string) (*HubReadmeResponse, error) {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" || strings.Contains(repo, "..") {
		return nil, fmt.Errorf("invalid repo %q", repo)
	}

	var readmeURL, pageURL string
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "modelscope", "ms":
		readmeURL = fmt.Sprintf("%s/models/%s/resolve/master/README.md", c.modelScopeEndpoint, repo)
		pageURL = fmt.Sprintf("%s/models/%s", c.modelScopeEndpoint, repo)
	case "huggingface", "hf":
		readmeURL = fmt.Sprintf("%s/%s/raw/main/README.md", c.hfEndpoint, repo)
		pageURL = fmt.Sprintf("%s/%s", c.hfEndpoint, repo)
	default:
		return nil, fmt.Errorf("unsupported hub source %q", source)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, readmeURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "modelsphere-model-store/0.1")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch readme: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &HubReadmeResponse{
			Source: source,
			Repo:   repo,
			URL:    pageURL,
			Readme: fmt.Sprintf("# %s\n\n未能加载远程 README.md（HTTP %d）。你仍可以直接选择目标节点并保存下载。", repo, resp.StatusCode),
		}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}

	return &HubReadmeResponse{
		Source: source,
		Repo:   repo,
		URL:    pageURL,
		Readme: stripFrontMatter(string(raw)),
	}, nil
}

func stripFrontMatter(md string) string {
	trimmed := strings.TrimSpace(md)
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return md
	}
	rest := trimmed[4:]
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return md
	}
	after := rest[idx+4:]
	return strings.TrimLeft(after, "\r\n")
}
