import { useCallback, useEffect, useMemo, useState } from "react";
import {
  ChevronDown,
  Copy,
  Download,
  FolderKanban,
  MoreVertical,
  Plus,
  Rocket,
  RotateCcw,
  Search,
  Trash2,
  XCircle,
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
  StatusIndicator,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
  useCopy,
  type ResourceColumn,
  type StatusVariant,
} from "@modelsphere/ui";
import {
  formatBytes,
  formatDateTime,
  type ModelFileItem,
  type ModelState,
  type ModelStoreApi,
  type NodeSummary,
  type SourceProvider,
  type StoreConfig,
} from "./api";
import { AddModelFileModal } from "./AddModelFileModal";

interface ModelFileListProps {
  api: ModelStoreApi;
  canCreate: boolean;
  canDelete: boolean;
  onDeployModel?: (item: ModelFileItem) => void;
}

const DEFAULT_CONFIG: StoreConfig = {
  modelDirs: ["/data/model"],
  labelPrefix: "model.modelsphere.dev",
  stagingDirName: ".staging",
  downloaderEnabled: true,
  defaultCatalogScheme: "ms",
};

function stateMeta(item: ModelFileItem): { label: string; variant: StatusVariant; animated?: boolean } {
  switch (item.state) {
    case "ready":
      return { label: "Ready", variant: "success" };
    case "downloading":
      return { label: "Downloading", variant: "info", animated: true };
    case "pending":
      return { label: "Pending", variant: "info", animated: true };
    case "incomplete":
      return { label: "Incomplete", variant: "warning" };
    case "failed":
      return { label: "Failed", variant: "error" };
    case "deleting":
      return { label: "Deleting", variant: "warning", animated: true };
    default:
      return { label: String(item.state), variant: "neutral" };
  }
}

type StateFilterValue = "all" | "downloading" | "ready" | "incomplete" | "failed" | "deleting";

const STATE_FILTER_OPTIONS: Array<{ value: StateFilterValue; label: string }> = [
  { value: "all", label: "全部状态" },
  { value: "downloading", label: "下载中" },
  { value: "ready", label: "Ready" },
  { value: "incomplete", label: "Incomplete" },
  { value: "failed", label: "Failed" },
  { value: "deleting", label: "Deleting" },
];

function stateSortRank(state: ModelState): number {
  switch (state) {
    case "downloading":
      return 0;
    case "pending":
      return 1;
    case "deleting":
      return 2;
    case "failed":
      return 3;
    case "incomplete":
      return 4;
    case "ready":
      return 5;
    default:
      return 6;
  }
}

function matchesStateFilter(state: ModelState, filter: StateFilterValue): boolean {
  if (filter === "all") return true;
  if (filter === "downloading") return state === "downloading" || state === "pending";
  return state === filter;
}

export function ModelFileList({ api, canCreate, canDelete, onDeployModel }: ModelFileListProps) {
  const [storeConfig, setStoreConfig] = useState<StoreConfig>(DEFAULT_CONFIG);
  const [nodes, setNodes] = useState<NodeSummary[]>([]);
  const [items, setItems] = useState<ModelFileItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");

  // Filters & table state
  const [search, setSearch] = useState("");
  const [nodeFilter, setNodeFilter] = useState("all");
  const [stateFilter, setStateFilter] = useState<StateFilterValue>("all");
  const [selectedIds, setSelectedIds] = useState<Set<string>>(new Set());
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(10);
  const [sort, setSort] = useState<{ key: string; order: "asc" | "desc" } | null>(null);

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
      const [cfg, nodeList, fileList] = await Promise.all([
        api.getConfig(signal).catch(() => DEFAULT_CONFIG),
        api.listNodes(signal),
        api.listModelFiles(undefined, signal),
      ]);
      if (signal?.aborted) return;
      setStoreConfig(cfg);
      setNodes(nodeList);
      setItems(fileList);
    } catch (err: unknown) {
      if (signal?.aborted) return;
      setError(err instanceof Error ? err.message : "加载模型文件列表失败");
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [api]);

  useEffect(() => {
    const ctrl = new AbortController();
    setLoading(true);
    void loadAll(ctrl.signal);
    return () => ctrl.abort();
  }, [loadAll]);

  // Auto-poll every 5s whenever any model is actively pending/downloading/deleting.
  const hasActiveJobs = useMemo(
    () => items.some((it) => it.state === "pending" || it.state === "downloading" || it.state === "deleting"),
    [items],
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
      downloading: 0,
      ready: 0,
      incomplete: 0,
      failed: 0,
      deleting: 0,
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
      if (it.state === "downloading" || it.state === "pending") counts.downloading += 1;
      else if (it.state in counts) counts[it.state as Exclude<StateFilterValue, "all" | "downloading">] += 1;
    }
    return counts;
  }, [items, search, nodeFilter]);

  const filtered = useMemo(() => {
    const needle = search.trim().toLowerCase();
    const list = items.filter((it) => {
      if (nodeFilter !== "all" && it.node !== nodeFilter) return false;
      if (!matchesStateFilter(it.state, stateFilter)) return false;
      if (!needle) return true;
      return [it.source, it.node, it.relPath, it.fullPath, it.key, it.name].some((s) =>
        s.toLowerCase().includes(needle),
      );
    });
    if (!sort) {
      return [...list].sort((a, b) => {
        const rankDiff = stateSortRank(a.state) - stateSortRank(b.state);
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
    const hasOnlyActive = targets.every((t) => t.state === "pending" || t.state === "downloading");
    setDeleteDialog({ targets, deleteDisk: !hasOnlyActive && !targets.every((t) => t.sourceType === "local-registered") });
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
      await api.retryModelFile(item.node, item.key);
      await loadAll();
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "重试下载失败");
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
      width: 44,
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
      width: 240,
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
      width: 150,
      render: (row) => <span className="mstore:font-mono mstore:text-xs">{row.node}</span>,
    },
    {
      key: "state",
      title: "状态",
      sortable: true,
      width: 210,
      render: (row) => {
        const meta = stateMeta(row);
        const rawPct =
          row.state === "downloading" && row.expectedBytes > 0
            ? Math.min(99, (row.downloadedBytes / row.expectedBytes) * 100)
            : null;
        const pctLabel =
          rawPct === null
            ? null
            : rawPct > 0 && rawPct < 10
              ? `${Math.max(0.1, Number(rawPct.toFixed(1)))}%`
              : `${Math.round(rawPct)}%`;
        return (
          <div className="mstore:space-y-1">
            <Tooltip>
              <TooltipTrigger render={<div className="mstore:inline-flex mstore:items-center mstore:gap-1.5" />}>
                <StatusIndicator variant={meta.variant} animated={meta.animated} label={meta.label} />
                {pctLabel !== null && (
                  <span className="mstore:font-mono mstore:text-xs mstore:text-muted-foreground">{pctLabel}</span>
                )}
              </TooltipTrigger>
              {row.message && <TooltipContent>{row.message}</TooltipContent>}
            </Tooltip>
            {row.state === "downloading" && (
              <>
                <div className="mstore:h-1.5 mstore:w-36 mstore:overflow-hidden mstore:rounded-full mstore:bg-muted">
                  {rawPct !== null ? (
                    <div
                      className="mstore:h-full mstore:rounded-full mstore:bg-primary mstore:transition-all"
                      style={{ width: `${Math.max(rawPct, row.downloadedBytes > 0 ? 2 : 0)}%` }}
                    />
                  ) : (
                    <div className="mstore-progress-indeterminate mstore:h-full mstore:rounded-full mstore:bg-primary" />
                  )}
                </div>
                <div className="mstore:font-mono mstore:text-[11px] mstore:text-muted-foreground">
                  {row.expectedBytes > 0
                    ? `${formatBytes(row.downloadedBytes)} / ${formatBytes(row.expectedBytes)}`
                    : row.downloadedBytes > 0
                      ? `已下载 ${formatBytes(row.downloadedBytes)}`
                      : "准备下载…"}
                </div>
              </>
            )}
          </div>
        );
      },
    },
    {
      key: "relPath",
      title: "存储路径",
      width: 230,
      render: (row) => (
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
      ),
    },
    {
      key: "sizeBytes",
      title: "文件大小",
      sortable: true,
      width: 140,
      render: (row) => {
        if (row.state === "downloading") {
          const shown = row.expectedBytes > 0 ? row.expectedBytes : row.downloadedBytes;
          return (
            <span className="mstore:font-mono mstore:text-xs">
              {row.expectedBytes > 0 && row.downloadedBytes > 0
                ? `${formatBytes(row.downloadedBytes)} / ${formatBytes(row.expectedBytes)}`
                : formatBytes(shown)}
            </span>
          );
        }
        return <span className="mstore:font-mono mstore:text-xs">{formatBytes(row.sizeBytes)}</span>;
      },
    },
    {
      key: "createdAt",
      title: "创建时间",
      sortable: true,
      width: 170,
      render: (row) => (
        <span className="mstore:font-mono mstore:text-xs mstore:text-muted-foreground">
          {formatDateTime(row.createdAt)}
        </span>
      ),
    },
    {
      key: "actions",
      title: "操作",
      width: 112,
      fixed: "right",
      hideable: false,
      render: (row) => (
        <div className="mstore:flex mstore:items-center mstore:gap-1">
          {row.state === "ready" && onDeployModel && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    variant="ghost"
                    size="icon"
                    className="mstore:size-7"
                    aria-label="一键部署该模型"
                    onClick={() => onDeployModel(row)}
                  />
                }
              >
                <Rocket className="mstore:size-3.5" />
              </TooltipTrigger>
              <TooltipContent>在该节点部署推理服务（自动锁定节点并填入模型路径）</TooltipContent>
            </Tooltip>
          )}
          {(row.state === "downloading" || row.state === "pending") && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    variant="ghost"
                    size="icon"
                    className="mstore:size-7"
                    aria-label="下载状态"
                    onClick={() => copy(row.message || `${row.downloadedBytes} bytes`)}
                  />
                }
              >
                <Download className="mstore:size-3.5 mstore:text-primary" />
              </TooltipTrigger>
              <TooltipContent>{row.message || "正在下载中"}</TooltipContent>
            </Tooltip>
          )}
          {row.state === "failed" && canCreate && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    variant="ghost"
                    size="icon"
                    className="mstore:size-7"
                    aria-label="重试下载"
                    onClick={() => handleRetry(row)}
                  />
                }
              >
                <RotateCcw className="mstore:size-3.5" />
              </TooltipTrigger>
              <TooltipContent>重试下载</TooltipContent>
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
              <DropdownMenuItem onClick={() => copy(row.fullPath)}>
                <Copy className="mstore:mr-2 mstore:size-3.5" />
                复制完整路径
              </DropdownMenuItem>
              <DropdownMenuItem onClick={() => copy(`${storeConfig.labelPrefix}/${row.key}=${row.state}`)}>
                <Copy className="mstore:mr-2 mstore:size-3.5" />
                复制节点标签
              </DropdownMenuItem>
              {row.state === "ready" && onDeployModel && (
                <DropdownMenuItem onClick={() => onDeployModel(row)}>
                  <Rocket className="mstore:mr-2 mstore:size-3.5" />
                  使用此模型部署
                </DropdownMenuItem>
              )}
              {row.state === "failed" && canCreate && (
                <DropdownMenuItem onClick={() => handleRetry(row)}>
                  <RotateCcw className="mstore:mr-2 mstore:size-3.5" />
                  重试下载
                </DropdownMenuItem>
              )}
              {canDelete && (
                <>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    variant="destructive"
                    onClick={() => openDeleteFor([row])}
                  >
                    {row.state === "downloading" || row.state === "pending" ? (
                      <>
                        <XCircle className="mstore:mr-2 mstore:size-3.5" />
                        取消下载
                      </>
                    ) : (
                      <>
                        <Trash2 className="mstore:mr-2 mstore:size-3.5" />
                        删除模型文件…
                      </>
                    )}
                  </DropdownMenuItem>
                </>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      ),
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
        storeConfig={storeConfig}
        onClose={() => setAddModal((cur) => ({ ...cur, open: false }))}
        onCreated={() => {
          setPage(1);
          setSearch("");
          if (stateFilter !== "all" && stateFilter !== "downloading") {
            setStateFilter("all");
          }
          void loadAll();
        }}
      />

      <ConfirmDialog
        open={!!deleteDialog}
        onOpenChange={(open) => {
          if (!open) setDeleteDialog(null);
        }}
        tone="destructive"
        title={
          deleteDialog?.targets.length === 1 &&
          (deleteDialog.targets[0].state === "downloading" || deleteDialog.targets[0].state === "pending")
            ? "取消模型下载"
            : "删除模型文件"
        }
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
              {deleteDialog.targets.every((t) => t.sourceType === "local-registered") ? (
                <p className="mstore:text-sm mstore:text-muted-foreground">
                  此操作仅注销外部目录记录并移除节点标签，不会删除主机上的模型文件。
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
                    勾选后会给节点打上 deleting 标签并清理对应权重目录；不勾选则仅取消下载/移除标签，保留已有权重文件。
                  </span>
                </span>
              </label>}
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
