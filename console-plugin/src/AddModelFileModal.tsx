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
} from "lucide-react";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  Checkbox,
  Input,
  Label,
  LoadingBlock,
  SectionCard,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetCancelButton,
  SheetContent,
  SheetDescription,
  SheetTitle,
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from "@modelsphere/ui";
import {
  describeNodeAgentIssue,
  formatBytes,
  formatCompactCount,
  formatRelativeTime,
  hasNodeGPU,
  isNodeAgentHealthy,
  pickPreferredNode,
  previewLabelKey,
  suggestRepoSubdir,
  suggestSubdir,
  type HubModel,
  type HubReadmeResponse,
  type ModelFileItem,
  type ModelStoreApi,
  type NodeSummary,
  type SourceProvider,
  type StoreConfig,
} from "./api";
import { MarkdownPreview } from "./MarkdownPreview";

export interface CreatedModelSummary {
  label: string;
  node: string;
  source: SourceProvider;
}

interface AddModelFileModalProps {
  open: boolean;
  initialSource?: SourceProvider;
  api: ModelStoreApi;
  nodes: NodeSummary[];
  existingItems?: ModelFileItem[];
  storeConfig: StoreConfig;
  onClose: () => void;
  onCreated: (summary?: CreatedModelSummary) => void;
}

const QUANT_OPTIONS = ["all", "GGUF", "FP8", "W8A8", "W4A8", "AWQ", "GPTQ"];
const SORT_OPTIONS = [
  { value: "trending", label: "趋势" },
  { value: "downloads", label: "下载最多" },
  { value: "likes", label: "点赞最多" },
];
const SOURCE_OPTIONS: Array<{ value: SourceProvider; label: string }> = [
  { value: "modelscope", label: "ModelScope" },
  { value: "huggingface", label: "Hugging Face" },
  { value: "local", label: "本地目录" },
];

export function AddModelFileModal({
  open,
  initialSource = "modelscope",
  api,
  nodes,
  existingItems = [],
  storeConfig,
  onClose,
  onCreated,
}: AddModelFileModalProps) {
  const [source, setSource] = useState<SourceProvider>(
    storeConfig.downloaderEnabled ? initialSource : "local",
  );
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
  const [customRepo, setCustomRepo] = useState("");
  const [selectedNode, setSelectedNode] = useState(() => pickPreferredNode(nodes));
  const [targetDir, setTargetDir] = useState(storeConfig.modelDirs[0] ?? "");
  const [targetSubdir, setTargetSubdir] = useState("");
  const [subdirTouched, setSubdirTouched] = useState(false);
  const [localPath, setLocalPath] = useState("");
  const [localName, setLocalName] = useState("");
  const [nameTouched, setNameTouched] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [prewarm, setPrewarm] = useState(false);
  const [submitError, setSubmitError] = useState("");
  const searchInputRef = useRef<HTMLInputElement>(null);
  const isHubSource = source === "modelscope" || source === "huggingface";

  useEffect(() => {
    if (open) {
      setSource(storeConfig.downloaderEnabled ? initialSource : "local");
      setSubmitError("");
      setPrewarm(false);
      setLocalPath("");
      setLocalName("");
      setNameTouched(false);
      setSelectedModel(null);
      setReadmeData(null);
      setModels([]);
      setTotalModels(0);
      setSearchError("");
      setCustomRepo("");
      setTargetSubdir("");
      setSubdirTouched(false);
    }
  }, [open, initialSource, storeConfig.downloaderEnabled]);

  useEffect(() => {
    setSelectedNode((current) => {
      const currentInfo = nodes.find((node) => node.name === current);
      if (currentInfo && isNodeAgentHealthy(currentInfo)) {
        return current;
      }
      return pickPreferredNode(nodes);
    });
  }, [nodes]);

  const currentNode = nodes.find((node) => node.name === selectedNode);
  const rootDirs = currentNode?.modelDirs.length
    ? currentNode.modelDirs
    : storeConfig.modelDirs;
  useEffect(() => {
    setTargetDir((current) =>
      rootDirs.includes(current) ? current : (rootDirs[0] ?? ""),
    );
  }, [rootDirs]);

  useEffect(() => {
    if (!open || !isHubSource || !storeConfig.downloaderEnabled) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        event.key === "/" &&
        !["INPUT", "TEXTAREA", "SELECT"].includes(
          document.activeElement?.tagName ?? "",
        ) &&
        !(
          document.activeElement instanceof HTMLElement &&
          document.activeElement.isContentEditable
        )
      ) {
        event.preventDefault();
        searchInputRef.current?.focus();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, isHubSource, storeConfig.downloaderEnabled]);

  useEffect(() => {
    const timer = setTimeout(() => {
      setDebouncedQuery(query);
      setPage(1);
    }, 300);
    return () => clearTimeout(timer);
  }, [query]);

  useEffect(() => {
    if (
      !open ||
      !storeConfig.downloaderEnabled ||
      (source !== "modelscope" && source !== "huggingface")
    )
      return;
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
        setSelectedModel(
          (previous) =>
            res.items.find((model) => model.id === previous?.id) ??
            res.items[0] ??
            null,
        );
      })
      .catch((error: unknown) => {
        if (ctrl.signal.aborted) return;
        setModels([]);
        setTotalModels(0);
        setSelectedModel(null);
        setSearchError(error instanceof Error ? error.message : "搜索模型失败");
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setSearchLoading(false);
      });
    return () => ctrl.abort();
  }, [
    open,
    storeConfig.downloaderEnabled,
    source,
    debouncedQuery,
    sortBy,
    quant,
    page,
    api,
  ]);

  useEffect(() => {
    setReadmeData(null);
    setReadmeLoading(false);
    if (
      !open ||
      !storeConfig.downloaderEnabled ||
      (source !== "modelscope" && source !== "huggingface") ||
      !selectedModel
    )
      return;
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
  }, [open, storeConfig.downloaderEnabled, source, selectedModel?.id, api]);

  const activeRepo = selectedModel?.id ?? customRepo;
  useEffect(() => {
    if (!subdirTouched) setTargetSubdir(suggestRepoSubdir(activeRepo));
  }, [activeRepo, subdirTouched]);

  const currentDisk =
    currentNode?.disks?.find((disk) => disk.path === targetDir) ??
    currentNode?.disks?.[0];
  const totalPages = Math.max(1, Math.ceil(totalModels / 15));
  const finalPath = `${targetDir.replace(/\/+$/, "")}/${targetSubdir || "<目录名>"}`;
  const stagingPath = `${targetDir.replace(/\/+$/, "")}/${storeConfig.stagingDirName || ".staging"}/${targetSubdir || "<目录名>"}`;
  const cleanLocalPath =
    localPath.trim().replace(/\/+$/, "") ||
    (localPath.trim().startsWith("/") ? "/" : "");
  const localModelName = localName.trim() || suggestSubdir(cleanLocalPath);
  const scanDirs = rootDirs;
  const inScanDirs =
    cleanLocalPath.startsWith("/") &&
    scanDirs.some((dir) => {
      const root = dir.replace(/\/+$/, "");
      return cleanLocalPath === root || cleanLocalPath.startsWith(`${root}/`);
    });

  const unhealthyNodes = nodes.filter((node) => !isNodeAgentHealthy(node));
  const selectedNodeHealthy = isNodeAgentHealthy(currentNode);
  const existingDuplicate = existingItems.find(
    (item) =>
      item.node === selectedNode &&
      item.fullPath === (source === "local" ? cleanLocalPath : finalPath),
  );

  const handleSave = async () => {
    if (!selectedNode) {
      setSubmitError("暂无可用的健康节点，请先排查节点下载代理状态");
      return;
    }
    if (!selectedNodeHealthy) {
      setSubmitError(
        describeNodeAgentIssue(currentNode) ??
          `节点 ${selectedNode} 当前不可用，请更换其他健康节点`,
      );
      return;
    }
    if (source === "local") {
      if (!localPath.trim().startsWith("/")) {
        setSubmitError("请输入以 / 开头的绝对目录路径");
        return;
      }
    } else {
      if (!storeConfig.downloaderEnabled) {
        setSubmitError("当前未启用下载器，请添加本地目录");
        return;
      }
      if (!targetDir) {
        setSubmitError("当前节点未配置模型根目录");
        return;
      }
      if (!activeRepo.trim()) {
        setSubmitError("请先选择或输入模型仓库");
        return;
      }
      if (!targetSubdir.trim()) {
        setSubmitError("请填写目标本地目录名");
        return;
      }
    }
    setSubmitting(true);
    setSubmitError("");
    await api
      .createModelFile(
        source === "local"
          ? {
              source,
              prewarm,
              nodes: [selectedNode],
              localPath: cleanLocalPath,
              ...(localModelName ? { name: localModelName } : {}),
            }
          : {
              source,
              prewarm,
              repo: activeRepo.trim(),
              nodes: [selectedNode],
              targetDir,
              targetSubdir: targetSubdir.trim(),
              sizeBytes: readmeData?.sizeBytes || selectedModel?.sizeBytes,
            },
      )
      .then(() => {
        onCreated({
          label: source === "local" ? localModelName || cleanLocalPath : targetSubdir.trim() || activeRepo.trim(),
          node: selectedNode,
          source,
        });
        onClose();
      })
      .catch((error: unknown) => {
        setSubmitError(
          error instanceof Error ? error.message : "添加模型文件失败",
        );
      })
      .finally(() => setSubmitting(false));
  };

  const nodeSelector = (
    <div className="mstore:space-y-1.5">
      <Label htmlFor="mstore-model-node">节点 *</Label>
      <Select
        value={selectedNode}
        onValueChange={(value) => {
          if (value) setSelectedNode(value);
        }}
      >
        <SelectTrigger id="mstore-model-node" className="mstore:w-full">
          <SelectValue placeholder={unhealthyNodes.length === nodes.length && nodes.length > 0 ? "暂无代理就绪的节点" : "选择目标节点"} />
        </SelectTrigger>
        <SelectContent>
          {nodes.map((node) => {
            const healthy = isNodeAgentHealthy(node);
            const gpuText = hasNodeGPU(node)
              ? `${node.gpuProduct || "GPU"}${node.gpuCount ? ` × ${node.gpuCount}` : ""}`
              : "无 GPU（仅存文件）";
            const issueTag = !healthy
              ? ` · ${node.nodeReady === false || !node.ready ? "节点未就绪" : `代理未就绪（${node.agentStatus || "NotReady"}）`}`
              : "";
            return (
              <SelectItem key={node.name} value={node.name} disabled={!healthy}>
                {node.name} · {gpuText}
                {issueTag}
              </SelectItem>
            );
          })}
        </SelectContent>
      </Select>
      {currentNode && hasNodeGPU(currentNode) && (
        <p className="mstore:text-xs mstore:text-muted-foreground">
          GPU：{currentNode.gpuProduct || "GPU"}
          {currentNode.gpuCount ? ` × ${currentNode.gpuCount}` : ""}
        </p>
      )}
      {currentNode && !hasNodeGPU(currentNode) && (
        <p className="mstore:text-xs mstore:text-amber-600 dark:mstore:text-amber-400">
          该节点无 GPU（仅用于存储权重文件），无法在该节点直接启动 GPU 推理服务。
        </p>
      )}
      {currentDisk && (
        <p className="mstore:text-xs mstore:text-muted-foreground">
          磁盘可用：{formatBytes(currentDisk.availableBytes)} /{" "}
          {formatBytes(currentDisk.totalBytes)}
        </p>
      )}
      {unhealthyNodes.length > 0 && (
        <Alert variant="warning">
          <AlertDescription className="mstore:space-y-1 mstore:text-xs">
            <p className="mstore:font-medium">
              以下节点已自动置灰，不可选为下载目标（请联系管理员排查 model-store DaemonSet）：
            </p>
            <ul className="mstore:list-disc mstore:space-y-0.5 mstore:pl-4">
              {unhealthyNodes.map((node) => (
                <li key={node.name} className="mstore:break-words">
                  <span className="mstore:font-mono">{node.name}</span>：
                  {describeNodeAgentIssue(node)}
                </li>
              ))}
            </ul>
          </AlertDescription>
        </Alert>
      )}
      {existingDuplicate && (
        <Alert>
          <AlertDescription className="mstore:break-words mstore:text-xs">
            节点 <span className="mstore:font-mono">{existingDuplicate.node}</span> 已存在目录{" "}
            <span className="mstore:font-mono">{existingDuplicate.fullPath}</span>（状态：
            {existingDuplicate.file.state === "ready" ? "Ready" : existingDuplicate.file.state}
            ），可直接前往列表部署，或修改本地目录名避免覆盖。
          </AlertDescription>
        </Alert>
      )}
    </div>
  );
  const errorAlert = submitError && (
    <Alert variant="destructive">
      <AlertDescription>{submitError}</AlertDescription>
    </Alert>
  );

  return (
    <Sheet
      open={open}
      dirty={
        source === "local"
          ? !!localPath.trim() || nameTouched
          : subdirTouched || !!customRepo.trim()
      }
      onOpenChange={(next) => {
        if (!next && !submitting) onClose();
      }}
    >
      <SheetContent
        side="right"
        size="full"
        className="mstore-sheet mstore:gap-0 mstore:p-0"
      >
        <TooltipProvider>
          <header className="mstore-sheet-header">
            <SheetTitle>添加模型文件</SheetTitle>
            <SheetDescription className="mstore:sr-only">
              从模型仓库下载，或注册节点上已有的模型目录。
            </SheetDescription>
            <div
              className="mstore-source-tabs"
              role="group"
              aria-label="模型来源"
            >
              {SOURCE_OPTIONS.map((option) => (
                <button
                  key={option.value}
                  className="mstore-source-tab"
                  type="button"
                  aria-pressed={source === option.value}
                  disabled={
                    submitting ||
                    (!storeConfig.downloaderEnabled && option.value !== "local")
                  }
                  onClick={() => {
                    if (option.value === source) return;
                    setSource(option.value);
                    setSelectedModel(null);
                    setModels([]);
                    setTotalModels(0);
                    setReadmeData(null);
                    setReadmeLoading(false);
                    setSearchLoading(false);
                    setSearchError("");
                    setSubmitError("");
                    setCustomRepo("");
                    setQuery("");
                    setDebouncedQuery("");
                    setPage(1);
                    setTargetSubdir("");
                    setSubdirTouched(false);
                  }}
                >
                  {option.label}
                </button>
              ))}
            </div>
          </header>
          <div className="mstore-sheet-body" data-fill={isHubSource}>
            {source === "local" ? (
              <div className="mstore-grid-2">
                <SectionCard
                  title="添加本地模型目录"
                  icon={<HardDrive className="mstore:size-4" />}
                >
                  <div className="mstore:space-y-5">
                    <p className="mstore:text-sm mstore:leading-relaxed mstore:text-muted-foreground">
                      注册节点上已存在的模型目录，无需复制或下载文件。目录可以位于默认扫描目录（
                      {scanDirs.length ? scanDirs.join("、") : "/data/model"}
                      ）之外；添加后会显示在模型文件列表中，并尝试关联模型库（Catalog）中的模型及配方，推理部署时自动锁定到所选节点。
                    </p>
                    {!storeConfig.downloaderEnabled && (
                      <Alert>
                        <AlertDescription>
                          当前未启用下载器，可以直接添加节点上的本地模型目录。
                        </AlertDescription>
                      </Alert>
                    )}
                    {nodeSelector}
                    <div className="mstore:space-y-1.5">
                      <Label htmlFor="mstore-local-path">
                        节点本地目录绝对路径 *
                      </Label>
                      <Input
                        id="mstore-local-path"
                        value={localPath}
                        onChange={(event) => {
                          const value = event.currentTarget.value;
                          setLocalPath(value);
                          if (!nameTouched) setLocalName(suggestSubdir(value));
                        }}
                        placeholder="/data/weights/Qwen3-32B"
                        aria-invalid={
                          !!localPath.trim() &&
                          !localPath.trim().startsWith("/")
                        }
                      />
                      <p className="mstore:text-xs mstore:text-muted-foreground">
                        填写所选节点上的现有目录，以 / 开头。
                      </p>
                    </div>
                    <div className="mstore:space-y-1.5">
                      <Label htmlFor="mstore-local-name">模型名称 / 标识</Label>
                      <Input
                        id="mstore-local-name"
                        value={localName}
                        onChange={(event) => {
                          setLocalName(event.currentTarget.value);
                          setNameTouched(true);
                        }}
                        placeholder="Qwen/Qwen3-32B"
                      />
                      <p className="mstore:text-xs mstore:leading-relaxed mstore:text-muted-foreground">
                        默认使用目录名。用于列表展示、节点标签键和配方匹配；可填写模型标识，例如
                        Qwen/Qwen3-32B。
                      </p>
                    </div>
                    {errorAlert}
                  </div>
                </SectionCard>
                <aside>
                  <SectionCard title="配置预览">
                    <dl className="mstore-config-preview">
                      {[
                        ["目标节点", selectedNode || "未选择"],
                        ["完整路径", cleanLocalPath || "未填写"],
                        ["模型标识", localModelName || "未填写"],
                        [
                          "节点标签",
                          `${storeConfig.labelPrefix}/${previewLabelKey(localModelName)}（核验通过且有调度需求后发布）`,
                        ],
                        ["来源类型", "Local (手动添加)"],
                        [
                          "扫描范围提示",
                          cleanLocalPath
                            ? inScanDirs
                              ? "在默认扫描目录内"
                              : "在默认扫描目录之外，可手动注册"
                            : "未填写",
                        ],
                      ].map(([label, value]) => (
                        <div key={label}>
                          <dt>{label}</dt>
                          <dd title={value}>{value}</dd>
                        </div>
                      ))}
                    </dl>
                  </SectionCard>
                </aside>
              </div>
            ) : (
              <div className="mstore-grid-3">
                <SectionCard
                  title="选择模型"
                  className="mstore-col"
                  padded={false}
                  contentClassName="mstore-sheet-card-content"
                >
                  <div className="mstore:space-y-2.5 mstore:border-b mstore:border-border mstore:p-3.5">
                    <div className="mstore:relative">
                      <Search className="mstore:pointer-events-none mstore:absolute mstore:left-2.5 mstore:top-1/2 mstore:size-4 mstore:-translate-y-1/2 mstore:text-muted-foreground" />
                      <Input
                        ref={searchInputRef}
                        type="search"
                        value={query}
                        onChange={(event) =>
                          setQuery(event.currentTarget.value)
                        }
                        placeholder="按 / 搜索模型"
                        className="mstore:pl-8"
                      />
                    </div>
                    <div className="mstore:grid mstore:grid-cols-2 mstore:gap-2">
                      <Select
                        value={sortBy}
                        onValueChange={(value) => {
                          if (value) {
                            setSortBy(value);
                            setPage(1);
                          }
                        }}
                      >
                        <SelectTrigger className="mstore:h-8 mstore:w-full mstore:text-xs">
                          <SelectValue>{SORT_OPTIONS.find((option) => option.value === sortBy)?.label}</SelectValue>
                        </SelectTrigger>
                        <SelectContent>
                          {SORT_OPTIONS.map((option) => (
                            <SelectItem key={option.value} value={option.value}>
                              {option.label}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                      <Select
                        value={quant}
                        onValueChange={(value) => {
                          if (value) {
                            setQuant(value);
                            setPage(1);
                          }
                        }}
                      >
                        <SelectTrigger className="mstore:h-8 mstore:w-full mstore:text-xs">
                          <SelectValue>{quant === "all" ? "全部量化" : quant}</SelectValue>
                        </SelectTrigger>
                        <SelectContent>
                          {QUANT_OPTIONS.map((option) => (
                            <SelectItem key={option} value={option}>
                              {option === "all" ? "全部量化" : option}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="mstore:flex mstore:items-center mstore:justify-between mstore:text-xs mstore:text-muted-foreground">
                      <div className="mstore:flex mstore:items-center mstore:gap-2">
                        <button
                          type="button"
                          aria-label="上一页"
                          disabled={page <= 1 || searchLoading}
                          onClick={() => setPage(page - 1)}
                          className="mstore:rounded mstore:p-1 mstore:hover:bg-muted mstore:disabled:opacity-40"
                        >
                          <ChevronLeft className="mstore:size-3.5" />
                        </button>
                        <span>
                          {page} / {totalPages.toLocaleString()}
                        </span>
                        <button
                          type="button"
                          aria-label="下一页"
                          disabled={page >= totalPages || searchLoading}
                          onClick={() => setPage(page + 1)}
                          className="mstore:rounded mstore:p-1 mstore:hover:bg-muted mstore:disabled:opacity-40"
                        >
                          <ChevronRight className="mstore:size-3.5" />
                        </button>
                      </div>
                      <span>共 {totalModels.toLocaleString()} 个</span>
                    </div>
                  </div>
                  <div className="mstore-model-list">
                    {searchLoading ? (
                      <LoadingBlock />
                    ) : searchError ? (
                      <Alert variant="warning" className="mstore:min-w-0">
                        <AlertDescription className="mstore:min-w-0 mstore:space-y-2 mstore:break-words mstore:text-xs">
                          <p className="mstore:break-all">
                            无法连接远程模型库：{searchError}。可在右侧下载目标中手动填写仓库 ID。
                          </p>
                          {source === "huggingface" && (
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              onClick={() => {
                                setSource("modelscope");
                                setSearchError("");
                                setPage(1);
                              }}
                            >
                              一键切换至 ModelScope
                            </Button>
                          )}
                        </AlertDescription>
                      </Alert>
                    ) : models.length === 0 ? (
                      <p className="mstore:py-8 mstore:text-center mstore:text-xs mstore:text-muted-foreground">
                        未找到匹配的模型
                      </p>
                    ) : (
                      models.map((model) => (
                        <button
                          key={model.id}
                          type="button"
                          className="mstore-choice-card"
                          aria-pressed={selectedModel?.id === model.id}
                          onClick={() => {
                            setSelectedModel(model);
                            setSubdirTouched(false);
                          }}
                        >
                          <span className="mstore:flex mstore:min-w-0 mstore:items-center mstore:gap-1.5 mstore:text-sm mstore:font-medium">
                            <Sparkles className="mstore:size-3.5 mstore:shrink-0 mstore:text-primary" />
                            <span className="mstore:truncate" title={model.id}>
                              {model.id}
                            </span>
                          </span>
                          <span className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-3 mstore:text-xs mstore:text-muted-foreground">
                            {model.updatedAt && (
                              <span>{formatRelativeTime(model.updatedAt)}</span>
                            )}
                            <span className="mstore:inline-flex mstore:items-center mstore:gap-1">
                              <Heart className="mstore:size-3" />
                              {formatCompactCount(model.likes)}
                            </span>
                            <span className="mstore:inline-flex mstore:items-center mstore:gap-1">
                              <Download className="mstore:size-3" />
                              {formatCompactCount(model.downloads)}
                            </span>
                          </span>
                        </button>
                      ))
                    )}
                  </div>
                </SectionCard>
                <SectionCard
                  title="模型详情"
                  className="mstore-col"
                  padded={false}
                  contentClassName="mstore-sheet-card-content"
                  actions={
                    selectedModel?.url ? (
                      <a
                        href={selectedModel.url}
                        target="_blank"
                        rel="noreferrer"
                        aria-label="打开模型仓库"
                        className="mstore:text-primary"
                      >
                        <ExternalLink className="mstore:size-4" />
                      </a>
                    ) : undefined
                  }
                >
                  {selectedModel ? (
                    <>
                      <div className="mstore:space-y-2 mstore:border-b mstore:border-border mstore:px-4 mstore:py-3.5">
                        <h3 className="mstore:break-words mstore:text-sm mstore:font-semibold">
                          {selectedModel.id}
                        </h3>
                        <div className="mstore:flex mstore:flex-wrap mstore:gap-1.5">
                          {(readmeData?.architecture ||
                            selectedModel.architecture) && (
                            <Badge variant="outline">
                              架构：
                              {readmeData?.architecture ||
                                selectedModel.architecture}
                            </Badge>
                          )}
                          {(readmeData?.task || selectedModel.task) && (
                            <Badge variant="secondary">
                              {readmeData?.task || selectedModel.task}
                            </Badge>
                          )}
                          {!!(readmeData?.sizeBytes || selectedModel.sizeBytes) && (
                            <Badge variant="outline">
                              预计大小：{formatBytes(readmeData?.sizeBytes || selectedModel.sizeBytes)}
                            </Badge>
                          )}
                        </div>
                      </div>
                      <div className="mstore-model-readme">
                        <p className="mstore:mb-2 mstore:text-xs mstore:font-medium mstore:text-muted-foreground">
                          README.md
                        </p>
                        {readmeLoading ? (
                          <LoadingBlock />
                        ) : (
                          <MarkdownPreview
                            markdown={
                              readmeData?.readme ||
                              selectedModel.description ||
                              "暂无模型说明。选择下载目标后，点击「开始下载」。"
                            }
                          />
                        )}
                      </div>
                    </>
                  ) : (
                    <div className="mstore:p-8 mstore:text-center mstore:text-sm mstore:text-muted-foreground">
                      在左侧选择模型，查看说明与元信息。
                    </div>
                  )}
                </SectionCard>
                <SectionCard
                  title="下载目标"
                  className="mstore-col"
                  contentClassName="mstore-target-content"
                >
                  <div className="mstore:space-y-4">
                    {nodeSelector}
                    {searchError && (
                      <div className="mstore:space-y-1.5">
                        <Label htmlFor="mstore-custom-repo">
                          模型仓库 ID *
                        </Label>
                        <Input
                          id="mstore-custom-repo"
                          value={customRepo}
                          onChange={(event) => {
                            setCustomRepo(event.currentTarget.value);
                            setSubdirTouched(false);
                          }}
                          placeholder="Qwen/Qwen3-32B"
                        />
                      </div>
                    )}
                    {rootDirs.length > 1 && (
                      <div className="mstore:space-y-1.5">
                        <Label htmlFor="mstore-root">模型根目录 *</Label>
                        <Select
                          value={targetDir}
                          onValueChange={(value) => {
                            if (value) setTargetDir(value);
                          }}
                        >
                          <SelectTrigger id="mstore-root" className="mstore:w-full">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            {rootDirs.map((dir) => (
                              <SelectItem key={dir} value={dir}>
                                {dir}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      </div>
                    )}
                    <div className="mstore:space-y-1.5">
                      <div className="mstore:flex mstore:items-center mstore:gap-1">
                        <Label htmlFor="mstore-target-subdir">本地目录 *</Label>
                        <Tooltip>
                          <TooltipTrigger
                            render={
                              <button
                                type="button"
                                aria-label="本地目录说明"
                                className="mstore:text-muted-foreground"
                              />
                            }
                          >
                            <CircleHelp className="mstore:size-3.5" />
                          </TooltipTrigger>
                          <TooltipContent>
                            模型根目录 {targetDir}{" "}
                            内的相对子目录。下载临时文件保存在同盘的{" "}
                            {storeConfig.stagingDirName || ".staging"}{" "}
                            下，完成后生效。
                          </TooltipContent>
                        </Tooltip>
                      </div>
                      <Input
                        id="mstore-target-subdir"
                        value={targetSubdir}
                        onChange={(event) => {
                          setTargetSubdir(event.currentTarget.value);
                          setSubdirTouched(true);
                        }}
                        placeholder="Qwen/Qwen3-32B"
                      />
                    </div>
                    <dl className="mstore-config-preview mstore-target-preview">
                      {[
                        ["最终路径", finalPath],
                        ["临时目录", stagingPath],
                        [
                          "节点标签",
                          `${storeConfig.labelPrefix}/${previewLabelKey(targetSubdir)}`,
                        ],
                      ].map(([label, value]) => (
                        <div key={label}>
                          <dt>{label}</dt>
                          <dd title={value}>{value}</dd>
                        </div>
                      ))}
                    </dl>
                    {errorAlert}
                  </div>
                </SectionCard>
              </div>
            )}
          </div>
          <footer className="mstore-sheet-footer">
            <label className="mstore:mr-auto mstore:flex mstore:items-center mstore:gap-2 mstore:text-sm">
              <Checkbox checked={prewarm} onCheckedChange={(value) => setPrewarm(value === true)} />
              预热此模型，核验就绪后发布调度标签
            </label>
            <SheetCancelButton disabled={submitting}>取消</SheetCancelButton>
            <Button onClick={handleSave} disabled={submitting || !selectedNode || !selectedNodeHealthy}>
              {submitting
                ? "提交中…"
                : source === "local"
                  ? "添加本地目录"
                  : "开始下载"}
            </Button>
          </footer>
        </TooltipProvider>
      </SheetContent>
    </Sheet>
  );
}
