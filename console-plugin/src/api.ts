export type ModelState =
  | "pending"
  | "downloading"
  | "ready"
  | "incomplete"
  | "failed"
  | "deleting";

export type SourceProvider = "modelscope" | "huggingface" | "local";

export interface DiskStatus {
  path: string;
  totalBytes: number;
  availableBytes: number;
}

export interface NodeSummary {
  name: string;
  ready: boolean;
  nodeReady?: boolean;
  agentReady?: boolean;
  agentStatus?: string;
  agentMessage?: string;
  gpuProduct?: string;
  gpuCount?: string;
  modelDirs: string[];
  disks?: DiskStatus[];
  readyCount: number;
}

export interface RecipeRef {
  catalog: string;
  model: string;
  displayName?: string;
  variantCount?: number;
}

export interface TaskFileProgress {
  path: string;
  sizeBytes?: number;
  inProgress?: boolean;
}

export interface PodReference {
  namespace: string;
  name: string;
  phase?: string;
  reason?: string;
}

export interface ModelReferenceReport {
  node: string;
  key: string;
  fullPath?: string;
  inUse: boolean;
  serviceReferences: number;
  deploymentPlanned?: boolean;
  prewarmRequested?: boolean;
  pods?: PodReference[];
  podCheckError?: string;
}

export interface AgentLogsResponse {
  node: string;
  namespace?: string;
  pod?: string;
  container?: string;
  agentStatus?: string;
  lines: number;
  truncated?: boolean;
  logs: string;
  error?: string;
}

export interface ModelFileItem {
  file: { state: "unknown" | "absent" | "ready" | "incomplete"; message?: string };
  task?: ModelTask;
  eligible: boolean;
  label?: string;
  matchedRecipe?: RecipeRef;
  serviceReferences?: number;
  inUse?: boolean;
  id: string;
  key: string;
  name: string;
  source: string;
  sourceType: string;
  node: string;
  state: ModelState;
  relPath: string;
  rootDir: string;
  fullPath: string;
  format?: string;
  sizeBytes: number;
  downloadedBytes: number;
  expectedBytes: number;
  fileCount: number;
  message?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface ModelTask {
  metadata: { name: string; creationTimestamp?: string };
  spec: { nodeName: string; modelKey: string; type: "download" | "verify" | "delete"; path: string; sourceRef?: string; retryOf?: string; cancelRequested?: boolean };
  status?: {
    state: "pending" | "running" | "verifying" | "succeeded" | "cancelled" | "failed";
    message?: string;
    progress?: number;
    downloadedBytes?: number;
    expectedBytes?: number;
    fileCount?: number;
    currentFile?: string;
    files?: TaskFileProgress[];
  };
}

export interface HubModel {
  id: string;
  name: string;
  source: string;
  description?: string;
  architecture?: string;
  task?: string;
  tags?: string[];
  likes: number;
  downloads: number;
  updatedAt?: string;
  sizeBytes?: number;
  url?: string;
}

export interface HubSearchResponse {
  source: string;
  page: number;
  pageSize: number;
  total: number;
  items: HubModel[];
}

export interface HubReadmeResponse {
  source: string;
  repo: string;
  url: string;
  architecture?: string;
  task?: string;
  tags?: string[];
  sizeBytes?: number;
  readme: string;
}

export interface StoreConfig {
  modelDirs: string[];
  labelPrefix: string;
  stagingDirName: string;
  downloaderEnabled: boolean;
  defaultCatalogScheme: string;
}

export interface CreateModelFileRequest {
  prewarm?: boolean;
  source: SourceProvider;
  repo?: string;
  localPath?: string;
  name?: string;
  revision?: string;
  nodes: string[];
  targetDir?: string;
  targetSubdir?: string;
  sizeBytes?: number;
}

export type Transport = (path: string, init?: RequestInit) => Promise<Response>;

export interface ModelStoreApi {
  listModelTasks: (signal?: AbortSignal) => Promise<ModelTask[]>;
  taskAction: (name: string, action: "retry" | "cancel") => Promise<void>;
  fileAction: (node: string, key: string, action: "verify" | "prewarm" | "release-prewarm") => Promise<void>;
  getConfig: (signal?: AbortSignal) => Promise<StoreConfig>;
  listNodes: (signal?: AbortSignal) => Promise<NodeSummary[]>;
  listModelFiles: (params?: { node?: string; q?: string; state?: string }, signal?: AbortSignal) => Promise<ModelFileItem[]>;
  createModelFile: (req: CreateModelFileRequest) => Promise<void>;
  deleteModelFile: (node: string, key: string, deleteDisk: boolean, force?: boolean) => Promise<void>;
  batchDelete: (items: Array<{ node: string; key: string }>, deleteDisk: boolean, force?: boolean) => Promise<void>;
  getModelReferences: (node: string, key: string, signal?: AbortSignal) => Promise<ModelReferenceReport>;
  getAgentLogs: (node: string, params?: { tailLines?: number; q?: string }, signal?: AbortSignal) => Promise<AgentLogsResponse>;
  retryModelFile: (node: string, key: string) => Promise<void>;
  searchHub: (params: {
    source: "modelscope" | "huggingface";
    q?: string;
    sort?: string;
    quant?: string;
    page?: number;
    pageSize?: number;
  }, signal?: AbortSignal) => Promise<HubSearchResponse>;
  fetchHubReadme: (source: "modelscope" | "huggingface", repo: string, signal?: AbortSignal) => Promise<HubReadmeResponse>;
}

const API_BASE = "/oapis/model-store.modelsphere.dev/v1alpha1/api/v1";

async function parseJson<T>(res: Response): Promise<T> {
  if (!res.ok) {
    let msg = `请求失败（HTTP ${res.status}）`;
    try {
      const body = (await res.json()) as { error?: string; message?: string };
      if (body.error || body.message) msg = body.error || body.message || msg;
    } catch {
      // ignore non-json error bodies
    }
    throw new Error(msg);
  }
  return (await res.json()) as T;
}

export function createApi(transport: Transport, base = API_BASE): ModelStoreApi {
  const jsonFetch = async <T,>(path: string, init?: RequestInit): Promise<T> => {
    const res = await transport(`${base}${path}`, {
      ...init,
      headers: {
        "Content-Type": "application/json",
        ...init?.headers,
      },
    });
    return parseJson<T>(res);
  };

  return {
    listModelTasks: async (signal) => {
      const data = await jsonFetch<{ items: ModelTask[] }>("/model-tasks", { signal });
      return data.items;
    },
    taskAction: async (name, action) => {
      await jsonFetch(`/model-tasks/${encodeURIComponent(name)}/${action}`, { method: "POST" });
    },
    fileAction: async (node, key, action) => {
      await jsonFetch(`/model-files/${encodeURIComponent(node)}/${encodeURIComponent(key)}/${action === "release-prewarm" ? "prewarm" : action}`, { method: action === "release-prewarm" ? "DELETE" : "POST" });
    },
    getConfig: (signal) => jsonFetch<StoreConfig>("/config", { signal }),
    listNodes: async (signal) => {
      const data = await jsonFetch<{ items: NodeSummary[] }>("/nodes", { signal });
      return data.items ?? [];
    },
    listModelFiles: async (params, signal) => {
      const q = new URLSearchParams();
      if (params?.node) q.set("node", params.node);
      if (params?.q) q.set("q", params.q);
      if (params?.state) q.set("state", params.state);
      const suffix = q.size ? `?${q}` : "";
      const data = await jsonFetch<{ items: ModelFileItem[] }>(`/model-files${suffix}`, { signal });
      return data.items ?? [];
    },
    createModelFile: async (req) => {
      await jsonFetch("/model-files", { method: "POST", body: JSON.stringify(req) });
    },
    deleteModelFile: async (node, key, deleteDisk, force = false) => {
      const q = new URLSearchParams({ deleteDisk: deleteDisk ? "true" : "false" });
      if (force) q.set("force", "true");
      await jsonFetch(
        `/model-files/${encodeURIComponent(node)}/${encodeURIComponent(key)}?${q}`,
        { method: "DELETE" },
      );
    },
    batchDelete: async (items, deleteDisk, force = false) => {
      await jsonFetch("/model-files", {
        method: "DELETE",
        body: JSON.stringify({ items, deleteDisk, ...(force ? { force: true } : {}) }),
      });
    },
    getModelReferences: (node, key, signal) =>
      jsonFetch<ModelReferenceReport>(
        `/model-files/${encodeURIComponent(node)}/${encodeURIComponent(key)}/references`,
        { signal },
      ),
    getAgentLogs: (node, params, signal) => {
      const q = new URLSearchParams();
      if (params?.tailLines) q.set("tailLines", String(params.tailLines));
      if (params?.q) q.set("q", params.q);
      const suffix = q.size ? `?${q}` : "";
      return jsonFetch<AgentLogsResponse>(
        `/nodes/${encodeURIComponent(node)}/agent-logs${suffix}`,
        { signal },
      );
    },
    retryModelFile: async (node, key) => {
      await jsonFetch(`/model-files/${encodeURIComponent(node)}/${encodeURIComponent(key)}/retry`, {
        method: "POST",
      });
    },
    searchHub: (params, signal) => {
      const q = new URLSearchParams({ source: params.source });
      if (params.q) q.set("q", params.q);
      if (params.sort) q.set("sort", params.sort);
      if (params.quant && params.quant !== "all") q.set("quant", params.quant);
      if (params.page) q.set("page", String(params.page));
      if (params.pageSize) q.set("pageSize", String(params.pageSize));
      return jsonFetch<HubSearchResponse>(`/hub/search?${q}`, { signal });
    },
    fetchHubReadme: (source, repo, signal) => {
      const q = new URLSearchParams({ source, repo });
      return jsonFetch<HubReadmeResponse>(`/hub/readme?${q}`, { signal });
    },
  };
}

export function formatBytes(bytes?: number): string {
  if (!bytes || bytes <= 0) return "—";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let val = bytes;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val >= 100 ? val.toFixed(1) : val.toFixed(2)} ${units[idx]}`;
}

export function formatCompactCount(n?: number): string {
  if (n === undefined || n === null) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(2)}k`;
  return String(n);
}

export function formatDateTime(iso?: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (v: number) => String(v).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function formatRelativeTime(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const diffSec = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
  if (diffSec < 3600) return `${Math.max(1, Math.floor(diffSec / 60))} 分钟前`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)} 小时前`;
  const days = Math.floor(diffSec / 86400);
  if (days < 30) return `${days} 天前`;
  return `${Math.floor(days / 30)} 个月前`;
}

export function suggestSubdir(repo: string): string {
  const clean = repo.trim().replace(/^\/+|\/+$/g, "");
  if (!clean) return "";
  const parts = clean.split("/");
  return parts[parts.length - 1] ?? clean;
}

export function suggestRepoSubdir(repo: string): string {
  const clean = repo.trim().replace(/^\/+|\/+$/g, "");
  if (!clean) return "";
  const parts = clean.split("/").filter(Boolean);
  if (parts.length >= 2) {
    return `${parts[0]}/${parts[1]}`;
  }
  return parts[0] ?? "";
}

export function hasNodeGPU(node?: NodeSummary): boolean {
  if (!node) return false;
  if (node.gpuProduct && node.gpuProduct.trim() !== "") return true;
  const count = Number(node.gpuCount);
  return Number.isFinite(count) && count > 0;
}

export function isNodeAgentHealthy(node?: NodeSummary): boolean {
  if (!node) return false;
  if (node.ready === false || node.nodeReady === false) return false;
  if (node.agentReady === false) return false;
  return true;
}

export function describeNodeAgentIssue(node?: NodeSummary): string | null {
  if (!node) return null;
  if (node.nodeReady === false || node.ready === false) {
    return "Kubernetes 节点未就绪";
  }
  if (node.agentReady === false) {
    const reason =
      node.agentStatus === "Missing"
        ? "未调度 model-store 下载代理 Pod"
        : node.agentStatus || "NotReady";
    return node.agentMessage
      ? `下载代理未就绪：${reason}（${node.agentMessage}）`
      : `下载代理未就绪：${reason}`;
  }
  return null;
}

function maxAvailableDiskBytes(node: NodeSummary): number {
  if (!node.disks?.length) return 0;
  return node.disks.reduce((best, disk) => Math.max(best, disk.availableBytes || 0), 0);
}

export function pickPreferredNode(nodes: NodeSummary[]): string {
  const healthy = nodes.filter(isNodeAgentHealthy);
  if (!healthy.length) return "";
  const sorted = [...healthy].sort((a, b) => {
    const gpuDiff = Number(hasNodeGPU(b)) - Number(hasNodeGPU(a));
    if (gpuDiff !== 0) return gpuDiff;
    const diskDiff = maxAvailableDiskBytes(b) - maxAvailableDiskBytes(a);
    if (diskDiff !== 0) return diskDiff;
    return a.name.localeCompare(b.name);
  });
  return sorted[0]?.name ?? "";
}

export interface TransferSample {
  bytes: number;
  atMs: number;
  speedBps?: number;
}

export function updateTransferSample(
  prev: TransferSample | undefined,
  bytes: number,
  atMs: number,
): TransferSample {
  if (!prev || bytes < prev.bytes || atMs <= prev.atMs) {
    return { bytes, atMs };
  }
  const deltaBytes = bytes - prev.bytes;
  const deltaSec = (atMs - prev.atMs) / 1000;
  if (deltaBytes === 0) {
    return { bytes, atMs: prev.atMs, speedBps: deltaSec > 15 ? 0 : prev.speedBps };
  }
  const instant = deltaBytes / deltaSec;
  const speedBps =
    prev.speedBps && prev.speedBps > 0 ? prev.speedBps * 0.4 + instant * 0.6 : instant;
  return { bytes, atMs, speedBps };
}

export function formatSpeed(bps?: number): string {
  if (!bps || bps <= 0) return "—";
  return `${formatBytes(bps)}/s`;
}

export function formatEta(
  downloadedBytes: number,
  expectedBytes: number,
  speedBps?: number,
): string {
  if (!speedBps || speedBps <= 0 || expectedBytes <= 0) return "—";
  const remaining = expectedBytes - downloadedBytes;
  if (remaining <= 0) return "即将完成";
  const sec = Math.ceil(remaining / speedBps);
  if (sec < 60) return `约 ${sec} 秒`;
  const min = Math.floor(sec / 60);
  const remSec = sec % 60;
  if (min < 60) return remSec > 0 ? `约 ${min} 分 ${remSec} 秒` : `约 ${min} 分钟`;
  const hours = Math.floor(min / 60);
  const remMin = min % 60;
  return remMin > 0 ? `约 ${hours} 小时 ${remMin} 分` : `约 ${hours} 小时`;
}

export function previewLabelKey(relPath: string): string {
  const clean = relPath.trim().replace(/^\/+|\/+$/g, "");
  if (!clean) return "<key>";
  const valid = /^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$/.test(clean);
  if (!clean.includes("/") && clean.length <= 63 && valid) return clean;
  const sanitized = clean.replace(/[^A-Za-z0-9_.-]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 54);
  return `${sanitized || "m"}-<hash>`;
}

export interface TaskTransitionEvent {
  task: ModelTask;
  from: string;
  to: "succeeded" | "failed";
}

const ACTIVE_TASK_STATES = new Set(["pending", "running", "verifying"]);

/**
 * Detect tasks that transitioned from an active state to succeeded or failed
 * between polls, so the UI can emit completion/failure toast notifications
 * without firing on initial page load.
 */
export function detectTaskTransitions(
  prevStates: Map<string, string>,
  nextTasks: ModelTask[],
): TaskTransitionEvent[] {
  const events: TaskTransitionEvent[] = [];
  for (const task of nextTasks) {
    const prev = prevStates.get(task.metadata.name);
    const cur = task.status?.state ?? "pending";
    if (prev && ACTIVE_TASK_STATES.has(prev) && (cur === "succeeded" || cur === "failed")) {
      events.push({ task, from: prev, to: cur });
    }
  }
  return events;
}
