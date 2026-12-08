import { useEffect, useRef, useState } from "react";
import {
  ChevronLeft,
  ChevronRight,
  CircleHelp,
  Download,
  ExternalLink,
  HardDrive,
  Heart,
  Search,
  Sparkles,
  X,
} from "lucide-react";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  LoadingBlock,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@modelsphere/ui";
import {
  formatBytes,
  formatCompactCount,
  formatRelativeTime,
  previewLabelKey,
  suggestSubdir,
  type HubModel,
  type HubReadmeResponse,
  type ModelStoreApi,
  type NodeSummary,
  type SourceProvider,
  type StoreConfig,
} from "./api";
import { MarkdownPreview } from "./MarkdownPreview";

interface AddModelFileModalProps {
  open: boolean;
  initialSource?: SourceProvider;
  api: ModelStoreApi;
  nodes: NodeSummary[];
  storeConfig: StoreConfig;
  onClose: () => void;
  onCreated: () => void;
}

const QUANT_OPTIONS = [
  { value: "all", label: "全部量化" },
  { value: "GGUF", label: "GGUF" },
  { value: "FP8", label: "FP8" },
  { value: "W8A8", label: "W8A8" },
  { value: "W4A8", label: "W4A8" },
  { value: "AWQ", label: "AWQ" },
  { value: "GPTQ", label: "GPTQ" },
];

const SORT_OPTIONS = [
  { value: "trending", label: "趋势" },
  { value: "downloads", label: "下载最多" },
  { value: "likes", label: "点赞最多" },
];

const SOURCE_OPTIONS: Array<{ value: SourceProvider; label: string }> = [
  { value: "modelscope", label: "ModelScope" },
  { value: "huggingface", label: "HuggingFace" },
  { value: "stage", label: "共享存储 (stage://)" },
  { value: "s3", label: "对象存储 (s3://)" },
];

export function AddModelFileModal({
  open,
  initialSource = "modelscope",
  api,
  nodes,
  storeConfig,
  onClose,
  onCreated,
}: AddModelFileModalProps) {
  const [source, setSource] = useState<SourceProvider>(initialSource);
  const [query, setQuery] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [sortBy, setSortBy] = useState("trending");
  const [quant, setQuant] = useState("all");
  const [page, setPage] = useState(1);

  const [searchLoading, setSearchLoading] = useState(false);
  const [searchError, setSearchError] = useState("");
  const [models, setModels] = useState<HubModel[]>([]);
  const [totalModels, setTotalModels] = useState(0);
  const [selectedModel, setSelectedModel] = useState<HubModel | null>(null);

  const [readmeLoading, setReadmeLoading] = useState(false);
  const [readmeData, setReadmeData] = useState<HubReadmeResponse | null>(null);

  // Target placement form (right pane)
  const [customRepo, setCustomRepo] = useState("");
  const [selectedNode, setSelectedNode] = useState(nodes[0]?.name ?? "");
  const [targetDir, setTargetDir] = useState(storeConfig.modelDirs[0] ?? "/data/model");
  const [targetSubdir, setTargetSubdir] = useState("");
  const [subdirTouched, setSubdirTouched] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState("");

  const searchInputRef = useRef<HTMLInputElement>(null);
  const isHubSource = source === "modelscope" || source === "huggingface";

  useEffect(() => {
    if (open) {
      setSource(initialSource);
      setSubmitError("");
    }
  }, [open, initialSource]);

  useEffect(() => {
    setSelectedNode((current) =>
      nodes.some((node) => node.name === current) ? current : (nodes[0]?.name ?? ""),
    );
  }, [nodes]);

  useEffect(() => {
    if (storeConfig.modelDirs.length > 0) {
      setTargetDir((current) =>
        storeConfig.modelDirs.includes(current) ? current : storeConfig.modelDirs[0],
      );
    }
  }, [storeConfig.modelDirs]);

  // Press "/" to focus the search box (matches GPUStack shortcut hint).
  useEffect(() => {
    if (!open || !isHubSource) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "/" && document.activeElement?.tagName !== "INPUT" && document.activeElement?.tagName !== "TEXTAREA") {
        e.preventDefault();
        searchInputRef.current?.focus();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, isHubSource]);

  useEffect(() => {
    const timer = setTimeout(() => {
      setDebouncedQuery(query);
      setPage(1);
    }, 300);
    return () => clearTimeout(timer);
  }, [query]);

  // Search ModelScope / HuggingFace when modal is open and hub source is selected.
  useEffect(() => {
    if (!open || !isHubSource) return;
    const ctrl = new AbortController();
    setSearchLoading(true);
    setSearchError("");
    api
      .searchHub(
        { source, q: debouncedQuery, sort: sortBy, quant, page, pageSize: 15 },
        ctrl.signal,
      )
      .then((res) => {
        if (ctrl.signal.aborted) return;
        setModels(res.items);
        setTotalModels(res.total);
        if (res.items.length > 0) {
          setSelectedModel((prev) =>
            prev && res.items.some((m) => m.id === prev.id) ? prev : res.items[0],
          );
        } else {
          setSelectedModel(null);
        }
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return;
        setSearchError(err instanceof Error ? err.message : "搜索模型失败");
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setSearchLoading(false);
      });
    return () => ctrl.abort();
  }, [open, isHubSource, source, debouncedQuery, sortBy, quant, page, api]);

  // Fetch README for currently selected model.
  useEffect(() => {
    if (!open || !isHubSource || !selectedModel) {
      setReadmeData(null);
      return;
    }
    const ctrl = new AbortController();
    setReadmeLoading(true);
    api
      .fetchHubReadme(source, selectedModel.id, ctrl.signal)
      .then((res) => {
        if (!ctrl.signal.aborted) setReadmeData(res);
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setReadmeData(null);
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setReadmeLoading(false);
      });
    return () => ctrl.abort();
  }, [open, isHubSource, source, selectedModel?.id, api]);

  // Auto-fill targetSubdir from selected repo unless user manually edited it.
  const activeRepo = isHubSource ? (selectedModel?.id ?? customRepo) : customRepo;
  useEffect(() => {
    if (!subdirTouched && activeRepo) {
      setTargetSubdir(suggestSubdir(activeRepo));
    }
  }, [activeRepo, subdirTouched]);

  const currentNodeObj = nodes.find((n) => n.name === selectedNode);
  const currentDisk = currentNodeObj?.disks?.find((d) => d.path === targetDir) ?? currentNodeObj?.disks?.[0];
  const totalPages = Math.max(1, Math.ceil(totalModels / 15));
  const computedLabelKey = previewLabelKey(targetSubdir);
  const stagingPathPreview = `${targetDir.replace(/\/+$/, "")}/${storeConfig.stagingDirName || ".staging"}/${targetSubdir || "<subdir>"}`;
  const finalPathPreview = `${targetDir.replace(/\/+$/, "")}/${targetSubdir || "<subdir>"}`;

  const handleSave = async () => {
    if (!activeRepo.trim()) {
      setSubmitError(isHubSource ? "请先选择或输入模型仓库" : "请输入源路径或 S3 地址");
      return;
    }
    if (!selectedNode) {
      setSubmitError("请选择目标节点");
      return;
    }
    if (!targetSubdir.trim()) {
      setSubmitError("请填写目标本地目录名");
      return;
    }

    setSubmitting(true);
    setSubmitError("");
    try {
      await api.createModelFile({
        source,
        repo: activeRepo.trim(),
        nodes: [selectedNode],
        targetDir,
        targetSubdir: targetSubdir.trim(),
        sizeBytes: selectedModel?.sizeBytes,
      });
      onCreated();
      onClose();
    } catch (err: unknown) {
      setSubmitError(err instanceof Error ? err.message : "提交下载任务失败");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogContent className="mstore:flex mstore:h-[84vh] mstore:max-w-[1180px] mstore:w-[95vw] mstore:flex-col mstore:gap-0 mstore:overflow-hidden mstore:p-0">
        <DialogHeader className="mstore:flex mstore:flex-row mstore:items-center mstore:justify-between mstore:border-b mstore:border-border mstore:px-5 mstore:py-3.5">
          <DialogTitle className="mstore:text-base mstore:font-semibold">添加模型文件</DialogTitle>
          <button
            type="button"
            aria-label="关闭"
            onClick={onClose}
            className="mstore:rounded-md mstore:p-1 mstore:text-muted-foreground mstore:hover:bg-muted mstore:hover:text-foreground"
          >
            <X className="mstore:size-4" />
          </button>
        </DialogHeader>

        {/* Three-column body matching GPUStack Add Model File layout */}
        <div className="mstore:grid mstore:min-h-0 mstore:flex-1 mstore:grid-cols-1 lg:mstore:grid-cols-[340px_1fr_320px]">
          {/* Left column: Model Search List */}
          <div className="mstore:flex mstore:min-h-0 mstore:flex-col mstore:border-b mstore:border-border lg:mstore:border-r lg:mstore:border-b-0">
            {isHubSource ? (
              <>
                <div className="mstore:space-y-2.5 mstore:border-b mstore:border-border mstore:p-3.5">
                  <div className="mstore:relative">
                    <Search className="mstore:pointer-events-none mstore:absolute mstore:left-2.5 mstore:top-1/2 mstore:size-4 mstore:-translate-y-1/2 mstore:text-muted-foreground" />
                    <Input
                      ref={searchInputRef}
                      type="search"
                      value={query}
                      onChange={(e) => setQuery(e.currentTarget.value)}
                      placeholder="按 / 开始搜索模型"
                      className="mstore:pl-8"
                    />
                  </div>
                  <div className="mstore:grid mstore:grid-cols-2 mstore:gap-2">
                    <Select value={sortBy} onValueChange={(v) => { if (v) { setSortBy(v); setPage(1); } }}>
                      <SelectTrigger className="mstore:h-8 mstore:text-xs">
                        <SelectValue placeholder="排序" />
                      </SelectTrigger>
                      <SelectContent>
                        {SORT_OPTIONS.map((opt) => (
                          <SelectItem key={opt.value} value={opt.value}>
                            排序: {opt.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <Select value={quant} onValueChange={(v) => { if (v) { setQuant(v); setPage(1); } }}>
                      <SelectTrigger className="mstore:h-8 mstore:text-xs">
                        <SelectValue placeholder="量化" />
                      </SelectTrigger>
                      <SelectContent>
                        {QUANT_OPTIONS.map((opt) => (
                          <SelectItem key={opt.value} value={opt.value}>
                            {opt.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="mstore:flex mstore:items-center mstore:justify-between mstore:text-xs mstore:text-muted-foreground">
                    <div className="mstore:flex mstore:items-center mstore:gap-2">
                      <button
                        type="button"
                        disabled={page <= 1}
                        onClick={() => setPage((p) => Math.max(1, p - 1))}
                        className="mstore:rounded mstore:p-1 mstore:hover:bg-muted disabled:mstore:opacity-40"
                        aria-label="上一页"
                      >
                        <ChevronLeft className="mstore:size-3.5" />
                      </button>
                      <span>{page} / {totalPages.toLocaleString()}</span>
                      <button
                        type="button"
                        disabled={page >= totalPages}
                        onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
                        className="mstore:rounded mstore:p-1 mstore:hover:bg-muted disabled:mstore:opacity-40"
                        aria-label="下一页"
                      >
                        <ChevronRight className="mstore:size-3.5" />
                      </button>
                    </div>
                    <span>共 {totalModels.toLocaleString()} 个</span>
                  </div>
                </div>

                <div className="mstore:min-h-0 mstore:flex-1 mstore:space-y-2 mstore:overflow-y-auto mstore:p-3">
                  {searchLoading && <LoadingBlock />}
                  {!searchLoading && searchError && (
                    <Alert variant="warning">
                      <AlertDescription className="mstore:text-xs">
                        无法连接远程模型库：{searchError}。你可以在右侧直接手动输入仓库名。
                      </AlertDescription>
                    </Alert>
                  )}
                  {!searchLoading && !searchError && models.length === 0 && (
                    <p className="mstore:py-8 mstore:text-center mstore:text-xs mstore:text-muted-foreground">
                      未找到匹配的模型
                    </p>
                  )}
                  {!searchLoading && models.map((m) => {
                    const active = selectedModel?.id === m.id;
                    return (
                      <button
                        key={m.id}
                        type="button"
                        onClick={() => {
                          setSelectedModel(m);
                          setSubdirTouched(false);
                        }}
                        className={`mstore:w-full mstore:rounded-lg mstore:border mstore:p-3 mstore:text-left mstore:transition-colors ${
                          active
                            ? "mstore:border-primary mstore:bg-accent/60"
                            : "mstore:border-border mstore:bg-card mstore:hover:border-primary/40 mstore:hover:bg-muted/50"
                        }`}
                      >
                        <div className="mstore:flex mstore:items-center mstore:gap-1.5 mstore:truncate mstore:text-sm mstore:font-medium">
                          <Sparkles className="mstore:size-3.5 mstore:shrink-0 mstore:text-primary" />
                          <span className="mstore:truncate" title={m.id}>{m.id}</span>
                        </div>
                        <div className="mstore:mt-2 mstore:flex mstore:items-center mstore:gap-3 mstore:text-xs mstore:text-muted-foreground">
                          {m.updatedAt && <span>{formatRelativeTime(m.updatedAt)}</span>}
                          <span className="mstore:inline-flex mstore:items-center mstore:gap-1">
                            <Heart className="mstore:size-3" /> {formatCompactCount(m.likes)}
                          </span>
                          <span className="mstore:inline-flex mstore:items-center mstore:gap-1">
                            <Download className="mstore:size-3" /> {formatCompactCount(m.downloads)}
                          </span>
                        </div>
                      </button>
                    );
                  })}
                </div>
              </>
            ) : (
              <div className="mstore:space-y-3 mstore:p-4">
                <p className="mstore:text-sm mstore:font-medium">
                  {source === "stage" ? "从共享存储拷贝到节点本地盘" : "从对象存储 S3 拉取模型"}
                </p>
                <p className="mstore:text-xs mstore:leading-relaxed mstore:text-muted-foreground">
                  {source === "stage"
                    ? "适合将 NFS / Lustre 共享目录上的模型权重预热到目标 GPU 节点的本地高速 NVMe 盘（支持断点续传和同盘原子生效）。"
                    : "适合内网 / 离线环境通过对象存储中转分发模型权重到 GPU 节点本地目录。"}
                </p>
                <div className="mstore:space-y-1.5">
                  <Label className="mstore:text-xs">
                    {source === "stage" ? "共享存储源路径 *" : "S3 路径 (bucket/prefix) *"}
                  </Label>
                  <Input
                    value={customRepo}
                    onChange={(e) => {
                      setCustomRepo(e.currentTarget.value);
                      setSubdirTouched(false);
                    }}
                    placeholder={source === "stage" ? "/mnt/nfs/models/qwen32" : "models-bucket/qwen32"}
                  />
                </div>
              </div>
            )}
          </div>

          {/* Middle column: Selected Model Details & README.md */}
          <div className="mstore:flex mstore:min-h-0 mstore:flex-col mstore:border-b mstore:border-border lg:mstore:border-r lg:mstore:border-b-0">
            {isHubSource && selectedModel ? (
              <>
                <div className="mstore:space-y-2 mstore:border-b mstore:border-border mstore:px-5 mstore:py-3.5">
                  <div className="mstore:flex mstore:items-center mstore:justify-between mstore:gap-2">
                    <h3 className="mstore:truncate mstore:text-sm mstore:font-semibold">{selectedModel.id}</h3>
                    {selectedModel.url && (
                      <a
                        href={selectedModel.url}
                        target="_blank"
                        rel="noreferrer"
                        className="mstore:inline-flex mstore:shrink-0 mstore:items-center mstore:gap-1 mstore:text-xs mstore:text-primary mstore:hover:underline"
                      >
                        <ExternalLink className="mstore:size-3.5" />
                      </a>
                    )}
                  </div>
                  <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-1.5">
                    {selectedModel.architecture && (
                      <Badge variant="outline" className="mstore:text-xs">
                        架构: {selectedModel.architecture}
                      </Badge>
                    )}
                    {selectedModel.task && (
                      <Badge variant="secondary" className="mstore:text-xs">
                        {selectedModel.task}
                      </Badge>
                    )}
                    {selectedModel.sizeBytes ? (
                      <Badge variant="outline" className="mstore:text-xs">
                        预计大小: {formatBytes(selectedModel.sizeBytes)}
                      </Badge>
                    ) : null}
                  </div>
                </div>
                <div className="mstore:min-h-0 mstore:flex-1 mstore:overflow-y-auto mstore:px-5 mstore:py-4">
                  <p className="mstore:mb-2 mstore:text-xs mstore:font-medium mstore:text-muted-foreground">README.md</p>
                  {readmeLoading ? (
                    <LoadingBlock />
                  ) : (
                    <MarkdownPreview
                      markdown={
                        readmeData?.readme ||
                        selectedModel.description ||
                        `# ${selectedModel.id}\n\n选择右侧目标节点与本地目录后，点击「保存」即可通过节点标签触发下载。`
                      }
                    />
                  )}
                </div>
              </>
            ) : (
              <div className="mstore:flex mstore:flex-1 mstore:flex-col mstore:items-center mstore:justify-center mstore:gap-2 mstore:p-8 mstore:text-center mstore:text-sm mstore:text-muted-foreground">
                <HardDrive className="mstore:size-8 mstore:opacity-40" />
                <p>
                  {isHubSource
                    ? "在左侧搜索并选择一个模型查看 README 与元信息"
                    : "在左侧填写源路径，在右侧选择目标节点与本地目录"}
                </p>
              </div>
            )}
          </div>

          {/* Right column: Target Placement Form */}
          <div className="mstore:flex mstore:min-h-0 mstore:flex-col mstore:justify-between mstore:bg-muted/20">
            <div className="mstore:space-y-4 mstore:overflow-y-auto mstore:p-4">
              <h4 className="mstore:text-sm mstore:font-semibold">选择目标位置</h4>

              <div className="mstore:space-y-1.5">
                <Label className="mstore:text-xs">来源 *</Label>
                <Select
                  value={source}
                  onValueChange={(v) => {
                    if (!v) return;
                    setSource(v as SourceProvider);
                    setSelectedModel(null);
                    setPage(1);
                    setSubdirTouched(false);
                  }}
                >
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {SOURCE_OPTIONS.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              {isHubSource && searchError && (
                <div className="mstore:space-y-1.5">
                  <Label className="mstore:text-xs">手动输入模型仓库 ID *</Label>
                  <Input
                    value={customRepo}
                    onChange={(e) => {
                      setCustomRepo(e.currentTarget.value);
                      setSubdirTouched(false);
                    }}
                    placeholder="例如 Qwen/Qwen2.5-32B-Instruct"
                  />
                </div>
              )}

              <div className="mstore:space-y-1.5">
                <Label className="mstore:text-xs">节点 *</Label>
                <Select value={selectedNode} onValueChange={(v) => { if (v) setSelectedNode(v); }}>
                  <SelectTrigger>
                    <SelectValue placeholder="选择目标节点" />
                  </SelectTrigger>
                  <SelectContent>
                    {nodes.map((n) => (
                      <SelectItem key={n.name} value={n.name}>
                        <div className="mstore:flex mstore:items-center mstore:gap-2">
                          <span>{n.name}</span>
                          {n.gpuProduct && (
                            <span className="mstore:text-xs mstore:text-muted-foreground">({n.gpuProduct})</span>
                          )}
                        </div>
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {currentDisk && (
                  <p className="mstore:text-xs mstore:text-muted-foreground">
                    磁盘可用空间：{formatBytes(currentDisk.availableBytes)} / {formatBytes(currentDisk.totalBytes)}
                  </p>
                )}
              </div>

              {storeConfig.modelDirs.length > 1 && (
                <div className="mstore:space-y-1.5">
                  <Label className="mstore:text-xs">模型根目录 *</Label>
                  <Select value={targetDir} onValueChange={(v) => { if (v) setTargetDir(v); }}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {storeConfig.modelDirs.map((d) => (
                        <SelectItem key={d} value={d}>
                          {d}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              )}

              <div className="mstore:space-y-1.5">
                <div className="mstore:flex mstore:items-center mstore:gap-1">
                  <Label className="mstore:text-xs">本地目录 *</Label>
                  <Tooltip>
                    <TooltipTrigger render={<button type="button" className="mstore:text-muted-foreground" aria-label="目录说明" />}>
                      <CircleHelp className="mstore:size-3.5" />
                    </TooltipTrigger>
                    <TooltipContent>
                      位于所选模型根目录（{targetDir}）内的相对子目录；下载临时目录同样位于同盘 {storeConfig.stagingDirName || ".staging"} 下，避免跨挂载盘空间不足。
                    </TooltipContent>
                  </Tooltip>
                </div>
                <Input
                  value={targetSubdir}
                  onChange={(e) => {
                    setTargetSubdir(e.currentTarget.value);
                    setSubdirTouched(true);
                  }}
                  placeholder="例如 qwen32"
                />
              </div>

              <div className="mstore:space-y-1.5 mstore:rounded-md mstore:border mstore:border-border mstore:bg-background mstore:p-3 mstore:text-xs">
                <div className="mstore:flex mstore:justify-between mstore:gap-2">
                  <span className="mstore:text-muted-foreground">最终路径</span>
                  <code className="mstore:truncate mstore:font-mono">{finalPathPreview}</code>
                </div>
                <div className="mstore:flex mstore:justify-between mstore:gap-2">
                  <span className="mstore:text-muted-foreground">临时目录</span>
                  <code className="mstore:truncate mstore:font-mono">{stagingPathPreview}</code>
                </div>
                <div className="mstore:flex mstore:justify-between mstore:gap-2">
                  <span className="mstore:text-muted-foreground">节点标签</span>
                  <code className="mstore:truncate mstore:font-mono">
                    {storeConfig.labelPrefix}/{computedLabelKey}
                  </code>
                </div>
              </div>

              {submitError && (
                <Alert variant="destructive">
                  <AlertDescription className="mstore:text-xs">{submitError}</AlertDescription>
                </Alert>
              )}
            </div>

            <div className="mstore:flex mstore:items-center mstore:justify-end mstore:gap-2 mstore:border-t mstore:border-border mstore:bg-background mstore:px-4 mstore:py-3">
              <Button variant="outline" onClick={onClose} disabled={submitting}>
                取消
              </Button>
              <Button onClick={handleSave} disabled={submitting}>
                {submitting ? "提交中…" : "保存"}
              </Button>
            </div>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
