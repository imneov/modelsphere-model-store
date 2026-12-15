import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ChevronDown,
  Copy,
  Eye,
  FolderKanban,
  MoreVertical,
  Plus,
  Rocket,
  RotateCcw,
  Search,
  Trash2,
} from "lucide-react";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  Checkbox,
  ConfirmDialog,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Input,
  PageBanner,
  ResourceTable,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetContent,
  SheetTitle,
  SheetDescription,
  StatusIndicator,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
  useCopy,
  type ResourceColumn,
  type StatusVariant,
} from "@modelsphere/ui";
import {
  describeNodeAgentIssue,
  formatBytes,
  formatDateTime,
  formatEta,
  formatSpeed,
  hasNodeGPU,
  isNodeAgentHealthy,
  updateTransferSample,
  type ModelFileItem,
  type ModelTask,
  type ModelStoreApi,
  type NodeSummary,
  type SourceProvider,
  type StoreConfig,
  type TransferSample,
} from "./api";
import { AddModelFileModal } from "./AddModelFileModal";

interface ModelFileListProps {
  api: ModelStoreApi;
  canCreate: boolean;
  canDelete: boolean;
  onDeployModel?: (item: ModelFileItem, labelPrefix: string) => void;
}

const DEFAULT_CONFIG: StoreConfig = {
  modelDirs: ["/data/model"],
  labelPrefix: "model.modelsphere.dev",
  stagingDirName: ".staging",
  downloaderEnabled: true,
  defaultCatalogScheme: "ms",
};

function stateMeta(item: ModelFileItem): { label: string; variant: StatusVariant; animated?: boolean } {
  switch (item.file.state) {
    case "ready":
      return { label: "Ready", variant: "success" };
    case "incomplete":
      return { label: "Incomplete", variant: "warning" };
    default:
      return { label: item.file.state === "absent" ? "无文件" : "待核验", variant: "neutral" };
  }
}

const TASK_TYPES = { download: "下载", verify: "核验", delete: "删除" };
const TASK_STATES = { pending: "等待执行", running: "执行中", verifying: "核验中", succeeded: "成功", cancelled: "已取消", failed: "失败" };

function taskActive(task?: ModelTask): boolean {
  return !!task && (!task.status || ["pending", "running", "verifying"].includes(task.status.state));
}

type StateFilterValue = "all" | ModelFileItem["file"]["state"];

const STATE_FILTER_OPTIONS: Array<{ value: StateFilterValue; label: string }> = [
  { value: "all", label: "全部文件状态" },
  { value: "ready", label: "Ready" },
  { value: "incomplete", label: "Incomplete" },
  { value: "unknown", label: "待核验" },
  { value: "absent", label: "无文件" },
];

function stateSortRank(state: ModelFileItem["file"]["state"]): number {
  return ["unknown", "incomplete", "absent", "ready"].indexOf(state);
}

const DEFAULT_COLUMN_VISIBILITY: Record<string, boolean> = {
  sizeBytes: false,
  createdAt: false,
};

export function ModelFileList({ api, canCreate, canDelete, onDeployModel }: ModelFileListProps) {
  const [storeConfig, setStoreConfig] = useState<StoreConfig>(DEFAULT_CONFIG);
  const [nodes, setNodes] = useState<NodeSummary[]>([]);
  const [items, setItems] = useState<ModelFileItem[]>([]);
  const [tasks, setTasks] = useState<ModelTask[]>([]);
  const [detailItemId, setDetailItemId] = useState<string | null>(null);
  const [detailFallback, setDetailFallback] = useState<ModelFileItem | null>(null);
  const [historyOpen, setHistoryOpen] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const transferSamplesRef = useRef<Map<string, TransferSample>>(new Map());
  const [transferSpeeds, setTransferSpeeds] = useState<Record<string, number>>({});

  // Filters & table state
  const [search, setSearch] = useState("");
  const [nodeFilter, setNodeFilter] = useState("all");
  const [stateFilter, setStateFilter] = useState<StateFilterValue>("all");
  const [selectedIds, setSelectedIds] = useState<Set<string>>(new Set());
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(10);
  const [sort, setSort] = useState<{ key: string; order: "asc" | "desc" } | null>(null);
  const [columnVisibility, setColumnVisibility] = useState<Record<string, boolean>>(DEFAULT_COLUMN_VISIBILITY);

  // Modals
  const [addModal, setAddModal] = useState<{ open: boolean; source: SourceProvider }>({
    open: false,
    source: "modelscope",
  });
  const [deleteDialog, setDeleteDialog] = useState<{
    targets: ModelFileItem[];
    deleteDisk: boolean;
  } | null>(null);
  const [deleteBusy, setDeleteBusy] = useState(false);

  const { copy } = useCopy();

  const loadAll = useCallback(async (signal?: AbortSignal) => {
    setError("");
    try {
      const [nodeList, fileList, taskList] = await Promise.all([
        api.listNodes(signal),
        api.listModelFiles(undefined, signal),
        api.listModelTasks(signal),
      ]);
      if (signal?.aborted) return;
      setNodes(nodeList);
      setItems(fileList);
      setTasks(taskList);
      const now = Date.now();
      const nextSamples = new Map<string, TransferSample>();
      const nextSpeeds: Record<string, number> = {};
      for (const item of fileList) {
        if (!taskActive(item.task)) continue;
        const downloaded = item.task?.status?.downloadedBytes ?? item.downloadedBytes ?? 0;
        const sampleKey = item.task?.metadata.name || item.id;
        const sample = updateTransferSample(transferSamplesRef.current.get(sampleKey), downloaded, now);
        nextSamples.set(sampleKey, sample);
        if (sample.speedBps && sample.speedBps > 0) {
          nextSpeeds[item.id] = sample.speedBps;
        }
      }
      transferSamplesRef.current = nextSamples;
      setTransferSpeeds(nextSpeeds);
    } catch (err: unknown) {
      if (signal?.aborted) return;
      setError(err instanceof Error ? err.message : "加载模型文件列表失败");
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [api]);

  useEffect(() => {
    const ctrl = new AbortController();
    void api
      .getConfig(ctrl.signal)
      .then((cfg) => {
        if (!ctrl.signal.aborted) setStoreConfig(cfg);
      })
      .catch(() => {
        // fall back to DEFAULT_CONFIG
      });
    return () => ctrl.abort();
  }, [api]);

  const nodeMap = useMemo(
    () => new Map(nodes.map((node) => [node.name, node])),
    [nodes],
  );

  const openDetailFor = (row: ModelFileItem | null) => {
    setDetailItemId(row?.id ?? null);
    setDetailFallback(row);
    setHistoryOpen(true);
  };

  const activeDetailItem = useMemo(
    () => (detailItemId ? items.find((item) => item.id === detailItemId) ?? detailFallback : null),
    [detailItemId, items, detailFallback],
  );

  useEffect(() => {
    const ctrl = new AbortController();
    setLoading(true);
    void loadAll(ctrl.signal);
    return () => ctrl.abort();
  }, [loadAll]);

  // Include tasks whose files are absent so completion remains observable.
  const hasActiveJobs = useMemo(
    () => tasks.some(taskActive),
    [tasks],
  );
  useEffect(() => {
    if (!hasActiveJobs) return;
    const timer = setInterval(() => {
      void loadAll();
    }, 5000);
    return () => clearInterval(timer);
  }, [hasActiveJobs, loadAll]);

  const stateCounts = useMemo(() => {
    const counts: Record<StateFilterValue, number> = {
      all: 0,
      ready: 0,
      incomplete: 0,
      unknown: 0,
      absent: 0,
    };
    const needle = search.trim().toLowerCase();
    for (const it of items) {
      if (nodeFilter !== "all" && it.node !== nodeFilter) continue;
      if (
        needle &&
        ![it.source, it.node, it.relPath, it.fullPath, it.key, it.name].some((s) =>
          s.toLowerCase().includes(needle),
        )
      ) {
        continue;
      }
      counts.all += 1;
      counts[it.file.state] += 1;
    }
    return counts;
  }, [items, search, nodeFilter]);

  const filtered = useMemo(() => {
    const needle = search.trim().toLowerCase();
    const list = items.filter((it) => {
      if (nodeFilter !== "all" && it.node !== nodeFilter) return false;
      if (stateFilter !== "all" && it.file.state !== stateFilter) return false;
      if (!needle) return true;
      return [it.source, it.node, it.relPath, it.fullPath, it.key, it.name].some((s) =>
        s.toLowerCase().includes(needle),
      );
    });
    if (!sort) {
      return [...list].sort((a, b) => {
        const rankDiff = stateSortRank(a.file.state) - stateSortRank(b.file.state);
        if (rankDiff !== 0) return rankDiff;
        const ua = a.updatedAt ?? "";
        const ub = b.updatedAt ?? "";
        if (ua !== ub) return ub.localeCompare(ua);
        return a.id.localeCompare(b.id);
      });
    }
    return list;
  }, [items, search, nodeFilter, stateFilter, sort]);

  const allVisibleSelected =
    filtered.length > 0 && filtered.every((it) => selectedIds.has(it.id));

  const toggleSelectAll = (checked: boolean) => {
    if (checked) {
      setSelectedIds(new Set(filtered.map((it) => it.id)));
    } else {
      setSelectedIds(new Set());
    }
  };

  const toggleSelectRow = (id: string, checked: boolean) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  };

  const selectedItems = useMemo(
    () => items.filter((it) => selectedIds.has(it.id)),
    [items, selectedIds],
  );

  const openDeleteFor = (targets: ModelFileItem[]) => {
    setDeleteDialog({ targets, deleteDisk: !targets.some((t) => t.sourceType === "local-registered") });
  };

  const confirmDelete = async () => {
    if (!deleteDialog) return;
    setDeleteBusy(true);
    try {
      const payload = deleteDialog.targets.map((t) => ({ node: t.node, key: t.key }));
      if (payload.length === 1) {
        await api.deleteModelFile(payload[0].node, payload[0].key, deleteDialog.deleteDisk);
      } else {
        await api.batchDelete(payload, deleteDialog.deleteDisk);
      }
      setSelectedIds(new Set());
      setDeleteDialog(null);
      await loadAll();
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "删除失败");
    } finally {
      setDeleteBusy(false);
    }
  };

  const handleRetry = async (item: ModelFileItem) => {
    try {
      if (!item.task) return;
      await api.taskAction(item.task.metadata.name, "retry");
      await loadAll();
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "重试任务失败");
    }
  };

  const handleAction = async (item: ModelFileItem, action: "cancel" | "verify" | "prewarm" | "release-prewarm") => {
    try {
      if (action === "cancel" && item.task) await api.taskAction(item.task.metadata.name, "cancel");
      else if (action !== "cancel") await api.fileAction(item.node, item.key, action);
      await loadAll();
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "操作失败");
    }
  };

  const columns: ResourceColumn<ModelFileItem>[] = [
    {
      key: "select",
      title: (
        <Checkbox
          aria-label="全选"
          checked={allVisibleSelected}
          onCheckedChange={(v) => toggleSelectAll(v === true)}
        />
      ),
      visibilityLabel: "选择",
      width: 40,
      hideable: false,
      render: (row) => (
        <Checkbox
          aria-label={`选择 ${row.name}`}
          checked={selectedIds.has(row.id)}
          onCheckedChange={(v) => toggleSelectRow(row.id, v === true)}
        />
      ),
    },
    {
      key: "source",
      title: "来源",
      sortable: true,
      width: 210,
      render: (row) => (
        <div className="mstore:space-y-1 mstore:min-w-0">
          <Tooltip>
            <TooltipTrigger render={<div className="mstore:truncate mstore:font-medium" />}>
              {row.source}
            </TooltipTrigger>
            <TooltipContent>{row.source}</TooltipContent>
          </Tooltip>
          {row.matchedRecipe && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Badge variant="secondary" className="mstore:max-w-full mstore:text-xs" />
                }
              >
                <span className="mstore:truncate">
                  模型库: {row.matchedRecipe.displayName || row.matchedRecipe.model}
                  {row.matchedRecipe.variantCount ? ` · ${row.matchedRecipe.variantCount} 个配方` : ""}
                </span>
              </TooltipTrigger>
              <TooltipContent>
                已关联模型库（{row.matchedRecipe.catalog}）中的模型{" "}
                {row.matchedRecipe.displayName || row.matchedRecipe.model}
                {row.matchedRecipe.variantCount
                  ? `（共 ${row.matchedRecipe.variantCount} 个部署配方）`
                  : ""}
                ，点击右侧「部署」后可在向导中选择具体配方。
              </TooltipContent>
            </Tooltip>
          )}
        </div>
      ),
    },
    {
      key: "node",
      title: "节点",
      sortable: true,
      width: 156,
      render: (row) => {
        const nodeInfo = nodeMap.get(row.node);
        const issue = nodeInfo && !isNodeAgentHealthy(nodeInfo) ? describeNodeAgentIssue(nodeInfo) : null;
        return (
          <div className="mstore:space-y-1 mstore:min-w-0">
            <div className="mstore:truncate mstore:font-mono mstore:text-xs" title={row.node}>
              {row.node}
            </div>
            <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-1">
              {nodeInfo && !hasNodeGPU(nodeInfo) && (
                <Badge variant="outline" className="mstore:text-[11px] mstore:text-muted-foreground">
                  无 GPU
                </Badge>
              )}
              {issue && (
                <Tooltip>
                  <TooltipTrigger render={<Badge variant="destructive" className="mstore:cursor-help mstore:text-[11px]" />}>
                    代理异常
                  </TooltipTrigger>
                  <TooltipContent>{issue}</TooltipContent>
                </Tooltip>
              )}
            </div>
          </div>
        );
      },
    },
    {
      key: "state",
      title: "文件 / 调度",
      width: 180,
      render: (row) => {
        const meta = stateMeta(row);
        return (
          <div className="mstore:space-y-1">
            <button
              type="button"
              onClick={() => openDetailFor(row)}
              className="mstore:inline-flex mstore:items-center mstore:text-left mstore:hover:underline"
              title="查看文件与下载详情"
            >
              <StatusIndicator variant={meta.variant} label={meta.label} />
            </button>
            <div className="mstore:text-xs mstore:text-muted-foreground">{row.file.message}</div>
            <div className="mstore:text-xs">{row.eligible ? "可调度 · ready 标签已发布" : "不可调度 · 无 ready 标签"}</div>
            {row.eligible && <div className="mstore:break-all mstore:font-mono mstore:text-xs">{storeConfig.labelPrefix}/{row.key}=ready</div>}
          </div>
        );
      },
    },
    {
      key: "task",
      title: "最近任务",
      width: 216,
      render: (row) => {
        if (!row.task) return <span className="mstore:text-muted-foreground">无任务</span>;
        const nodeInfo = nodeMap.get(row.node);
        const taskState = row.task.status?.state ?? "pending";
        const agentIssue =
          taskState === "pending" && nodeInfo && !isNodeAgentHealthy(nodeInfo)
            ? describeNodeAgentIssue(nodeInfo)
            : null;
        const speedBps = transferSpeeds[row.id];
        return (
          <div className="mstore:space-y-1">
            <div className="mstore:text-sm">
              {TASK_TYPES[row.task.spec.type]} · {TASK_STATES[taskState]}
              {row.task.spec.cancelRequested && taskActive(row.task) ? " · 正在取消" : ""}
            </div>
            <button
              type="button"
              className="mstore:break-all mstore:text-left mstore:font-mono mstore:text-xs mstore:text-primary mstore:hover:underline"
              onClick={() => openDetailFor(row)}
            >
              {row.task.metadata.name}
            </button>
            {row.task.status?.progress !== undefined && (
              <div className="mstore:text-xs mstore:tabular-nums">
                {row.task.status.progress.toFixed(1)}%
                {speedBps ? ` · ${formatSpeed(speedBps)}` : ""}
              </div>
            )}
            {taskActive(row.task) && !agentIssue && (
              <div className="mstore:h-1.5 mstore:w-32 mstore:overflow-hidden mstore:rounded-full mstore:bg-muted">
                <div
                  className={
                    row.task.status?.progress === undefined
                      ? "mstore-progress-indeterminate mstore:h-full mstore:bg-primary"
                      : "mstore:h-full mstore:bg-primary"
                  }
                  style={
                    row.task.status?.progress === undefined
                      ? undefined
                      : { width: `${row.task.status.progress}%` }
                  }
                />
              </div>
            )}
            {!!row.task.status?.downloadedBytes && (
              <div className="mstore:text-xs mstore:tabular-nums">
                {formatBytes(row.task.status.downloadedBytes)} / {formatBytes(row.task.status.expectedBytes)}
              </div>
            )}
            {agentIssue ? (
              <div className="mstore:break-words mstore:text-xs mstore:text-destructive">
                阻塞原因：{agentIssue}
              </div>
            ) : (
              <div className="mstore:break-words mstore:text-xs mstore:text-muted-foreground">
                {row.task.status?.message}
              </div>
            )}
          </div>
        );
      },
    },
    {
      key: "relPath",
      title: "存储路径 / 大小",
      width: 210,
      render: (row) => (
        <div className="mstore:min-w-0 mstore:space-y-0.5">
          <Tooltip>
            <TooltipTrigger
              render={
                <button
                  type="button"
                  onClick={() => copy(row.fullPath)}
                  className="mstore:inline-flex mstore:max-w-full mstore:items-center mstore:gap-1 mstore:truncate mstore:font-mono mstore:text-xs mstore:text-foreground mstore:hover:text-primary"
                />
              }
            >
              <span className="mstore:truncate">{row.relPath}</span>
            </TooltipTrigger>
            <TooltipContent>点击复制完整路径：{row.fullPath}</TooltipContent>
          </Tooltip>
          <div className="mstore:text-xs mstore:tabular-nums mstore:text-muted-foreground">
            {formatBytes(row.sizeBytes)}
            {row.fileCount > 0 ? ` · ${row.fileCount} 个文件` : ""}
          </div>
        </div>
      ),
    },
    {
      key: "sizeBytes",
      title: "文件大小",
      sortable: true,
      width: 110,
      render: (row) => <span className="mstore:font-mono mstore:text-xs">{formatBytes(row.sizeBytes)}</span>,
    },
    {
      key: "createdAt",
      title: "创建时间",
      sortable: true,
      width: 156,
      render: (row) => (
        <span className="mstore:font-mono mstore:text-xs mstore:text-muted-foreground">
          {formatDateTime(row.createdAt)}
        </span>
      ),
    },
    {
      key: "actions",
      title: "操作",
      width: 96,
      fixed: "right",
      hideable: false,
      render: (row) => {
        const nodeInfo = nodeMap.get(row.node);
        const nodeHasGPU = !nodeInfo || hasNodeGPU(nodeInfo);
        return (
        <div className="mstore:flex mstore:items-center mstore:gap-1">
          {row.eligible && !taskActive(row.task) && onDeployModel && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <span className="mstore:inline-flex">
                    <Button
                      variant="ghost"
                      size="icon"
                      className="mstore:size-7"
                      aria-label="一键部署该模型"
                      disabled={!nodeHasGPU}
                      onClick={() => onDeployModel(row, storeConfig.labelPrefix)}
                    >
                      <Rocket className="mstore:size-3.5" />
                    </Button>
                  </span>
                }
              />
              <TooltipContent>
                {nodeHasGPU
                  ? "在该节点部署推理服务（自动锁定节点并填入模型路径）"
                  : `节点 ${row.node} 无 GPU，无法在该节点直接部署 GPU 推理服务，请先下载权重到 GPU 节点`}
              </TooltipContent>
            </Tooltip>
          )}
          {row.task && ["failed", "cancelled"].includes(row.task.status?.state ?? "") && canCreate && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    variant="ghost"
                    size="icon"
                    className="mstore:size-7"
                    aria-label="重试任务"
                    onClick={() => handleRetry(row)}
                  />
                }
              >
                <RotateCcw className="mstore:size-3.5" />
              </TooltipTrigger>
              <TooltipContent>重试任务</TooltipContent>
            </Tooltip>
          )}
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <Button variant="ghost" size="icon" className="mstore:size-7" aria-label="更多操作" />
              }
            >
              <MoreVertical className="mstore:size-3.5" />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onClick={() => openDetailFor(row)}>
                <Eye className="mstore:mr-2 mstore:size-3.5" />
                查看详情与任务
              </DropdownMenuItem>
              <DropdownMenuItem onClick={() => copy(row.fullPath)}>
                <Copy className="mstore:mr-2 mstore:size-3.5" />
                复制完整路径
              </DropdownMenuItem>
              <DropdownMenuItem onClick={() => copy(row.eligible ? `${storeConfig.labelPrefix}/${row.key}=ready` : "未发布 ready 标签")}>
                <Copy className="mstore:mr-2 mstore:size-3.5" />
                复制节点标签
              </DropdownMenuItem>
              {row.eligible && !taskActive(row.task) && onDeployModel && (
                <DropdownMenuItem
                  disabled={!nodeHasGPU}
                  onClick={() => onDeployModel(row, storeConfig.labelPrefix)}
                >
                  <Rocket className="mstore:mr-2 mstore:size-3.5" />
                  {nodeHasGPU ? "使用此模型部署" : "使用此模型部署（当前节点无 GPU）"}
                </DropdownMenuItem>
              )}
              {row.task && ["failed", "cancelled"].includes(row.task.status?.state ?? "") && canCreate && (
                <DropdownMenuItem onClick={() => handleRetry(row)}>
                  <RotateCcw className="mstore:mr-2 mstore:size-3.5" />
                  重试任务
                </DropdownMenuItem>
              )}
              <DropdownMenuItem onClick={() => openDetailFor(row)}>任务历史</DropdownMenuItem>
              {canCreate && !taskActive(row.task) && (
                <DropdownMenuItem onClick={() => handleAction(row, "verify")}>重新核验文件</DropdownMenuItem>
              )}
              {canCreate && (
                <>
                  <DropdownMenuItem onClick={() => handleAction(row, "prewarm")}>请求预热</DropdownMenuItem>
                  <DropdownMenuItem onClick={() => handleAction(row, "release-prewarm")}>释放预热需求</DropdownMenuItem>
                </>
              )}
              {canCreate && taskActive(row.task) && !row.task?.spec.cancelRequested && (
                <DropdownMenuItem onClick={() => handleAction(row, "cancel")}>取消当前任务</DropdownMenuItem>
              )}
              {canDelete && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    variant="destructive"
                    onClick={() => openDeleteFor([row])}
                  >
                    <Trash2 className="mstore:mr-2 mstore:size-3.5" />
                    删除模型文件…
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
        );
      },
    },
  ];

  return (
    <div className="mstore:flex mstore:h-full mstore:min-h-0 mstore:flex-col">
      <PageBanner
        title="模型文件"
        icon={<FolderKanban className="mstore:size-5" />}
      />

      <div className="mstore:flex mstore:min-h-0 mstore:flex-1 mstore:flex-col mstore:overflow-hidden mstore:p-4">
        {error && (
          <Alert variant="destructive" className="mstore:mb-3">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        )}

        <ResourceTable
          data={filtered}
          columns={columns}
          columnVisibility={columnVisibility}
          onColumnVisibilityChange={setColumnVisibility}
          rowKey="id"
          height="fill"
          toolbarLayout="inline"
          loading={loading}
          page={Math.min(page, Math.max(1, Math.ceil(filtered.length / pageSize)))}
          pageSize={pageSize}
          onPageChange={setPage}
          onPageSizeChange={(next) => {
            setPageSize(next);
            setPage(1);
          }}
          sort={sort}
          onSortChange={(next) => {
            setSort(next);
            setPage(1);
          }}
          showRefresh
          onRefresh={() => {
            void loadAll();
          }}
          filters={
            <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-2">
              <div className="mstore:relative">
                <Search className="mstore:pointer-events-none mstore:absolute mstore:left-2.5 mstore:top-1/2 mstore:size-4 mstore:-translate-y-1/2 mstore:text-muted-foreground" />
                <Input
                  type="search"
                  className="mstore:w-56 mstore:pl-8"
                  aria-label="路径查询"
                  placeholder="路径查询"
                  value={search}
                  onChange={(e) => {
                    setSearch(e.currentTarget.value);
                    setPage(1);
                  }}
                />
              </div>

              <Select
                value={nodeFilter}
                onValueChange={(v) => {
                  if (!v) return;
                  setNodeFilter(v);
                  setPage(1);
                }}
              >
                <SelectTrigger className="mstore:w-44" aria-label="按节点筛选">
                  <SelectValue placeholder="按节点筛选">
                    {nodeFilter === "all" ? "全部节点" : nodeFilter}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">全部节点</SelectItem>
                  {nodes.map((n) => (
                    <SelectItem key={n.name} value={n.name}>
                      {n.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>

              <Select
                value={stateFilter}
                onValueChange={(v) => {
                  if (!v) return;
                  setStateFilter(v as StateFilterValue);
                  setPage(1);
                }}
              >
                <SelectTrigger className="mstore:w-36" aria-label="按状态筛选">
                  <SelectValue placeholder="按状态筛选">
                    {STATE_FILTER_OPTIONS.find((opt) => opt.value === stateFilter)?.label ?? "全部状态"}
                    {stateFilter !== "all" ? ` (${stateCounts[stateFilter]})` : ""}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  {STATE_FILTER_OPTIONS.map((opt) => (
                    <SelectItem key={opt.value} value={opt.value}>
                      {opt.label}
                      {opt.value !== "all" && stateCounts[opt.value] > 0 ? ` (${stateCounts[opt.value]})` : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          }
          toolbarLeft={
            <div className="mstore:flex mstore:items-center mstore:gap-2">
              {canCreate && (
                <DropdownMenu>
                  <DropdownMenuTrigger
                    render={
                      <Button>
                        <Plus className="mstore:size-4" />
                        添加模型文件
                        <ChevronDown className="mstore:ml-1 mstore:size-3.5" />
                      </Button>
                    }
                  />
                  <DropdownMenuContent align="end">
                    {storeConfig.downloaderEnabled && <>
                    <DropdownMenuItem onClick={() => setAddModal({ open: true, source: "modelscope" })}>
                      从 ModelScope 下载
                    </DropdownMenuItem>
                    <DropdownMenuItem onClick={() => setAddModal({ open: true, source: "huggingface" })}>
                      从 Hugging Face 下载
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    </>}
                    <DropdownMenuItem onClick={() => setAddModal({ open: true, source: "local" })}>
                      添加本地目录
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              )}

              <Button variant="outline" onClick={() => openDetailFor(null)}>任务历史</Button>
              {canDelete && (
                <Button
                  variant="outline"
                  disabled={selectedItems.length === 0}
                  onClick={() => openDeleteFor(selectedItems)}
                >
                  <Trash2 className="mstore:size-4" />
                  删除{selectedItems.length > 0 ? ` (${selectedItems.length})` : ""}
                </Button>
              )}
            </div>
          }
          emptyTitle={search || nodeFilter !== "all" || stateFilter !== "all" ? "未找到匹配的模型文件" : "暂无模型文件"}
          emptyAction={
            search || nodeFilter !== "all" || stateFilter !== "all" ? (
              <Button
                variant="outline"
                onClick={() => {
                  setSearch("");
                  setNodeFilter("all");
                  setStateFilter("all");
                  setPage(1);
                }}
              >
                清除筛选
              </Button>
            ) : canCreate ? (
              <Button onClick={() => setAddModal({ open: true, source: storeConfig.downloaderEnabled ? "modelscope" : "local" })}>
                <Plus className="mstore:size-4" />
                添加模型文件
              </Button>
            ) : undefined
          }
        />
      </div>

      <AddModelFileModal
        open={addModal.open}
        initialSource={addModal.source}
        api={api}
        nodes={nodes}
        existingItems={items}
        storeConfig={storeConfig}
        onClose={() => setAddModal((cur) => ({ ...cur, open: false }))}
        onCreated={() => {
          setPage(1);
          setSearch("");
          if (stateFilter !== "all") {
            setStateFilter("all");
          }
          void loadAll();
        }}
      />

      <Sheet dismissible open={historyOpen} onOpenChange={setHistoryOpen}>
        <SheetContent className="mstore:overflow-y-auto sm:mstore:max-w-xl">
          {activeDetailItem ? (() => {
            const detailNode = nodeMap.get(activeDetailItem.node);
            const detailHasGPU = !detailNode || hasNodeGPU(detailNode);
            const detailAgentIssue =
              detailNode && !isNodeAgentHealthy(detailNode) ? describeNodeAgentIssue(detailNode) : null;
            const detailMeta = stateMeta(activeDetailItem);
            const detailTask = activeDetailItem.task;
            const detailTaskState = detailTask?.status?.state ?? "pending";
            const detailSpeed = transferSpeeds[activeDetailItem.id];
            const detailDownloaded = detailTask?.status?.downloadedBytes ?? activeDetailItem.downloadedBytes ?? 0;
            const detailExpected = detailTask?.status?.expectedBytes ?? activeDetailItem.expectedBytes ?? 0;
            const detailTasks = tasks
              .filter(
                (task) =>
                  task.spec.nodeName === activeDetailItem.node &&
                  task.spec.modelKey === activeDetailItem.key,
              )
              .sort((a, b) =>
                (b.metadata.creationTimestamp ?? "").localeCompare(a.metadata.creationTimestamp ?? ""),
              );
            return (
              <div className="mstore:space-y-4">
                <div className="mstore:space-y-1">
                  <SheetTitle className="mstore:break-words">{activeDetailItem.name}</SheetTitle>
                  <SheetDescription className="mstore:break-all">
                    {activeDetailItem.source}
                  </SheetDescription>
                </div>

                {/* 1. Summary metadata card */}
                <div className="mstore:space-y-2.5 mstore:rounded-lg mstore:border mstore:border-border mstore:bg-muted/30 mstore:p-3.5 mstore:text-xs">
                  <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:justify-between mstore:gap-2">
                    <StatusIndicator variant={detailMeta.variant} label={detailMeta.label} />
                    <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-1.5">
                      <Badge variant="outline" className="mstore:font-mono">{activeDetailItem.node}</Badge>
                      {detailNode && (
                        <Badge variant={hasNodeGPU(detailNode) ? "secondary" : "outline"}>
                          {hasNodeGPU(detailNode)
                            ? `${detailNode.gpuProduct || "GPU"}${detailNode.gpuCount ? ` × ${detailNode.gpuCount}` : ""}`
                            : "无 GPU（仅存文件）"}
                        </Badge>
                      )}
                      {detailAgentIssue && <Badge variant="destructive">代理异常</Badge>}
                    </div>
                  </div>
                  <div className="mstore:flex mstore:items-center mstore:justify-between mstore:gap-2">
                    <span className="mstore:truncate mstore:font-mono mstore:text-foreground" title={activeDetailItem.fullPath}>
                      {activeDetailItem.fullPath}
                    </span>
                    <Button type="button" variant="ghost" size="sm" className="mstore:h-7 mstore:shrink-0 mstore:px-2" onClick={() => copy(activeDetailItem.fullPath)}>
                      <Copy className="mstore:mr-1 mstore:size-3" />
                      复制路径
                    </Button>
                  </div>
                  <div className="mstore:flex mstore:flex-wrap mstore:gap-x-4 mstore:gap-y-1 mstore:text-muted-foreground">
                    <span>文件大小：{formatBytes(activeDetailItem.sizeBytes)}</span>
                    {activeDetailItem.fileCount > 0 && <span>文件数：{activeDetailItem.fileCount}</span>}
                    <span>调度状态：{activeDetailItem.eligible ? "可调度（ready）" : "未就绪"}</span>
                  </div>
                </div>

                {/* 2. Live transfer & diagnostic section */}
                {detailAgentIssue && (
                  <Alert variant="destructive">
                    <AlertDescription className="mstore:space-y-1 mstore:text-xs">
                      <p className="mstore:font-medium">节点下载代理异常，任务无法被节点认领执行</p>
                      <p className="mstore:break-words">{detailAgentIssue}</p>
                    </AlertDescription>
                  </Alert>
                )}

                {detailTask && (
                  <div className="mstore:space-y-3 mstore:rounded-lg mstore:border mstore:border-border mstore:p-3.5">
                    <div className="mstore:flex mstore:items-center mstore:justify-between mstore:gap-2">
                      <span className="mstore:text-sm mstore:font-medium">
                        当前任务：{TASK_TYPES[detailTask.spec.type]} · {TASK_STATES[detailTaskState]}
                        {detailTask.spec.cancelRequested && taskActive(detailTask) ? "（正在取消）" : ""}
                      </span>
                      {detailTask.status?.progress !== undefined && (
                        <span className="mstore:font-mono mstore:text-sm mstore:font-semibold mstore:tabular-nums">
                          {detailTask.status.progress.toFixed(1)}%
                        </span>
                      )}
                    </div>
                    {taskActive(detailTask) && !detailAgentIssue && (
                      <div className="mstore:h-2 mstore:w-full mstore:overflow-hidden mstore:rounded-full mstore:bg-muted">
                        <div
                          className={
                            detailTask.status?.progress === undefined
                              ? "mstore-progress-indeterminate mstore:h-full mstore:bg-primary"
                              : "mstore:h-full mstore:bg-primary"
                          }
                          style={
                            detailTask.status?.progress === undefined
                              ? undefined
                              : { width: `${detailTask.status.progress}%` }
                          }
                        />
                      </div>
                    )}
                    {detailTask.spec.type === "download" && (taskActive(detailTask) || detailDownloaded > 0) && (
                      <div className="mstore:grid mstore:grid-cols-3 mstore:gap-2 mstore:rounded-md mstore:bg-muted/40 mstore:p-2.5 mstore:text-xs">
                        <div>
                          <div className="mstore:text-muted-foreground">已传输 / 预计</div>
                          <div className="mstore:mt-0.5 mstore:font-mono mstore:font-medium mstore:tabular-nums">
                            {formatBytes(detailDownloaded)} / {formatBytes(detailExpected)}
                          </div>
                        </div>
                        <div>
                          <div className="mstore:text-muted-foreground">实时速率</div>
                          <div className="mstore:mt-0.5 mstore:font-mono mstore:font-medium mstore:tabular-nums">
                            {taskActive(detailTask) ? formatSpeed(detailSpeed) : "—"}
                          </div>
                        </div>
                        <div>
                          <div className="mstore:text-muted-foreground">预计剩余</div>
                          <div className="mstore:mt-0.5 mstore:font-medium mstore:tabular-nums">
                            {taskActive(detailTask)
                              ? formatEta(detailDownloaded, detailExpected, detailSpeed)
                              : "—"}
                          </div>
                        </div>
                      </div>
                    )}
                    {detailTask.status?.message && (
                      <p className="mstore:break-words mstore:text-xs mstore:text-muted-foreground">
                        {detailTask.status.message}
                      </p>
                    )}
                  </div>
                )}

                {/* 3. Quick actions bar */}
                <div className="mstore:flex mstore:flex-wrap mstore:items-center mstore:gap-2">
                  {activeDetailItem.eligible && !taskActive(detailTask) && onDeployModel && (
                    <Button
                      size="sm"
                      disabled={!detailHasGPU}
                      onClick={() => {
                        setHistoryOpen(false);
                        onDeployModel(activeDetailItem, storeConfig.labelPrefix);
                      }}
                    >
                      <Rocket className="mstore:mr-1.5 mstore:size-3.5" />
                      {detailHasGPU ? "一键部署该模型" : "当前节点无 GPU，无法部署"}
                    </Button>
                  )}
                  {canCreate && detailTask && taskActive(detailTask) && !detailTask.spec.cancelRequested && (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => void handleAction(activeDetailItem, "cancel")}
                    >
                      取消当前任务
                    </Button>
                  )}
                  {canCreate && detailTask && ["failed", "cancelled"].includes(detailTaskState) && (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => void handleRetry(activeDetailItem)}
                    >
                      <RotateCcw className="mstore:mr-1.5 mstore:size-3.5" />
                      重试任务
                    </Button>
                  )}
                  {canCreate && !taskActive(detailTask) && (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => void handleAction(activeDetailItem, "verify")}
                    >
                      重新核验文件
                    </Button>
                  )}
                </div>

                {/* 4. Task history timeline */}
                <div className="mstore:space-y-2.5 mstore:border-t mstore:border-border mstore:pt-3">
                  <div className="mstore:text-xs mstore:font-medium mstore:text-muted-foreground">
                    任务历史时间线（共 {detailTasks.length} 条）
                  </div>
                  {detailTasks.length === 0 ? (
                    <p className="mstore:text-xs mstore:text-muted-foreground">暂无任务记录</p>
                  ) : (
                    detailTasks.map((task) => (
                      <div key={task.metadata.name} className="mstore:space-y-1 mstore:rounded-md mstore:border mstore:p-3 mstore:text-xs">
                        <div className="mstore:flex mstore:items-center mstore:justify-between mstore:gap-2">
                          <span className="mstore:font-medium mstore:text-foreground">
                            {TASK_TYPES[task.spec.type]} · {TASK_STATES[task.status?.state ?? "pending"]}
                          </span>
                          <span className="mstore:font-mono mstore:text-muted-foreground">
                            {formatDateTime(task.metadata.creationTimestamp)}
                          </span>
                        </div>
                        <div className="mstore:break-all mstore:font-mono mstore:text-muted-foreground">
                          {task.metadata.name}
                        </div>
                        {task.spec.retryOf && (
                          <div className="mstore:break-all mstore:text-muted-foreground">重试自 {task.spec.retryOf}</div>
                        )}
                        {task.status?.progress !== undefined && (
                          <div className="mstore:tabular-nums">进度：{task.status.progress.toFixed(1)}%</div>
                        )}
                        {task.status?.message && (
                          <div className="mstore:break-words mstore:text-muted-foreground">{task.status.message}</div>
                        )}
                      </div>
                    ))
                  )}
                </div>
              </div>
            );
          })() : (
            <>
              <SheetTitle>任务历史</SheetTitle>
              <SheetDescription>所有节点的任务记录，包括已移除的模型文件</SheetDescription>
              <div className="mstore:mt-4 mstore:space-y-3">
                {[...tasks]
                  .sort((a, b) => (b.metadata.creationTimestamp ?? "").localeCompare(a.metadata.creationTimestamp ?? ""))
                  .map((task) => (
                    <div key={task.metadata.name} className="mstore:space-y-1 mstore:rounded-md mstore:border mstore:p-3 mstore:text-sm">
                      <div>{TASK_TYPES[task.spec.type]} · {TASK_STATES[task.status?.state ?? "pending"]}</div>
                      <div className="mstore:text-xs">{task.spec.nodeName} · {task.spec.modelKey}</div>
                      <div className="mstore:break-all mstore:font-mono mstore:text-xs">{task.metadata.name}</div>
                      <div className="mstore:text-xs mstore:text-muted-foreground">{formatDateTime(task.metadata.creationTimestamp)}</div>
                      <div className="mstore:break-all mstore:text-xs">{task.spec.path}</div>
                      {task.spec.retryOf && <div className="mstore:break-all mstore:text-xs">重试自 {task.spec.retryOf}</div>}
                      {task.status?.progress !== undefined && <div>{task.status.progress.toFixed(1)}%</div>}
                      <div className="mstore:break-words">{task.status?.message}</div>
                      {canCreate && taskActive(task) && !task.spec.cancelRequested &&
                        <Button variant="outline" onClick={() => { void api.taskAction(task.metadata.name, "cancel").then(() => loadAll()).catch((err: unknown) => setError(err instanceof Error ? err.message : "取消失败")); }}>取消任务</Button>}
                      {canCreate && ["failed", "cancelled"].includes(task.status?.state ?? "") && !taskActive(items.find((item) => item.node === task.spec.nodeName && item.key === task.spec.modelKey)?.task) &&
                        <Button variant="outline" onClick={() => { void api.taskAction(task.metadata.name, "retry").then(() => loadAll()).catch((err: unknown) => setError(err instanceof Error ? err.message : "重试失败")); }}>重试任务</Button>}
                    </div>
                  ))}
                {tasks.length === 0 && <p className="mstore:text-xs mstore:text-muted-foreground">暂无任务记录</p>}
              </div>
            </>
          )}
        </SheetContent>
      </Sheet>

      <ConfirmDialog
        open={!!deleteDialog}
        onOpenChange={(open) => {
          if (!open) setDeleteDialog(null);
        }}
        tone="destructive"
        title="删除模型文件"
        description={
          deleteDialog ? (
            <div className="mstore:space-y-3">
              <p className="mstore:text-sm">
                确认操作以下 {deleteDialog.targets.length} 项模型文件记录？
              </p>
              <div className="mstore:flex mstore:flex-wrap mstore:gap-1.5">
                {deleteDialog.targets.map((t) => (
                  <Badge key={t.id} variant="outline" className="mstore:font-mono mstore:text-xs">
                    {t.node}: {t.relPath}
                  </Badge>
                ))}
              </div>
              {deleteDialog.targets.some((t) => t.sourceType === "local-registered") ? (
                <p className="mstore:text-sm mstore:text-muted-foreground">
                  包含外部注册目录，本次仅注销记录并移除节点标签，不会删除主机上的模型文件。
                </p>
              ) : <label className="mstore:flex mstore:cursor-pointer mstore:items-start mstore:gap-2 mstore:rounded-md mstore:border mstore:border-border mstore:p-2.5 mstore:text-xs">
                <Checkbox
                  checked={deleteDialog.deleteDisk}
                  onCheckedChange={(v) =>
                    setDeleteDialog((cur) => (cur ? { ...cur, deleteDisk: v === true } : null))
                  }
                />
                <span>
                  <strong className="mstore:block mstore:text-foreground">同时删除节点磁盘上的模型文件</strong>
                  <span className="mstore:text-muted-foreground">
                    勾选后创建删除任务并清理对应权重目录；不勾选则仅移除登记和调度需求，保留已有权重文件。
                  </span>
                </span>
              </label>}
              {deleteDialog.targets.some((t) => taskActive(t.task)) && (
                <p className="mstore:text-sm mstore:text-muted-foreground">
                  正在执行的任务会先被取消。选择删除磁盘文件时，删除任务等待取消完成后再清理目录；任务记录保留在历史中。
                </p>
              )}
            </div>
          ) : undefined
        }
        confirmLabel={deleteBusy ? "处理中…" : "确认"}
        loading={deleteBusy}
        onConfirm={confirmDelete}
      />
    </div>
  );
}
