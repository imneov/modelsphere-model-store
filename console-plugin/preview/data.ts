import type {
  CreateModelFileRequest,
  HubModel,
  HubReadmeResponse,
  ModelFileItem,
  ModelStoreApi,
  NodeSummary,
  StoreConfig,
} from "../src/api";
import { previewLabelKey, suggestSubdir } from "../src/api";

const DEMO_CONFIG: StoreConfig = {
  modelDirs: ["/data/model", "/mnt/disk0/models"],
  labelPrefix: "model.modelsphere.dev",
  stagingDirName: ".staging",
  downloaderEnabled: true,
  defaultCatalogScheme: "ms",
};

const DEMO_NODES: NodeSummary[] = [
  {
    name: "rg-member",
    ready: true,
    gpuProduct: "NVIDIA-H100-80GB-HBM3",
    gpuCount: "8",
    modelDirs: DEMO_CONFIG.modelDirs,
    disks: [
      { path: "/data/model", totalBytes: 4_000_000_000_000, availableBytes: 2_380_000_000_000 },
      { path: "/mnt/disk0/models", totalBytes: 8_000_000_000_000, availableBytes: 5_100_000_000_000 },
    ],
    readyCount: 1,
  },
  {
    name: "ascend-910b4-01",
    ready: true,
    gpuProduct: "Ascend-910B4",
    gpuCount: "8",
    modelDirs: DEMO_CONFIG.modelDirs,
    disks: [
      { path: "/data/model", totalBytes: 4_000_000_000_000, availableBytes: 3_120_000_000_000 },
    ],
    readyCount: 1,
  },
];

const DEMO_HUB_MODELS: HubModel[] = [
  {
    id: "XingChen-AGI/Xing4.1-Preview",
    name: "Xing4.1-Preview",
    source: "modelscope",
    architecture: "Xing4.1-Preview",
    task: "text-generation",
    likes: 221,
    downloads: 47970,
    updatedAt: new Date(Date.now() - 2 * 86400_000).toISOString(),
    sizeBytes: 573_206_000_000,
    url: "https://modelscope.cn/models/XingChen-AGI/Xing4.1-Preview",
  },
  {
    id: "unsloth/Qwen4-35B-A3B-GGUF",
    name: "Qwen4-35B-A3B-GGUF",
    source: "modelscope",
    architecture: "Qwen3MoE",
    task: "text-generation",
    likes: 198,
    downloads: 1_180_000,
    updatedAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
    sizeBytes: 21_500_000_000,
    url: "https://modelscope.cn/models/unsloth/Qwen4-35B-A3B-GGUF",
  },
  {
    id: "Qwen/Qwen2.5-32B-Instruct",
    name: "Qwen2.5-32B-Instruct",
    source: "modelscope",
    architecture: "Qwen2ForCausalLM",
    task: "text-generation",
    likes: 4820,
    downloads: 3_920_000,
    updatedAt: new Date(Date.now() - 14 * 86400_000).toISOString(),
    sizeBytes: 65_400_000_000,
    url: "https://modelscope.cn/models/Qwen/Qwen2.5-32B-Instruct",
  },
  {
    id: "deepseek-ai/DeepSeek-V4-Flash-FP8",
    name: "DeepSeek-V4-Flash-FP8",
    source: "modelscope",
    architecture: "DeepseekV3ForCausalLM",
    task: "text-generation",
    likes: 1640,
    downloads: 890_000,
    updatedAt: new Date(Date.now() - 5 * 86400_000).toISOString(),
    sizeBytes: 184_000_000_000,
    url: "https://modelscope.cn/models/deepseek-ai/DeepSeek-V4-Flash-FP8",
  },
];

const DEMO_READMES: Record<string, string> = {
  "XingChen-AGI/Xing4.1-Preview": `---
language: en
license: apache-2.0
---
<!-- Model card header -->
<div align="center"><h1>Xing4.1-Preview</h1></div>
<p align="right"><strong>Model card</strong> · <a href="https://modelscope.cn/models/XingChen-AGI/Xing4.1-Preview">中文</a></p>

> Local weights support node-pinned deployment.

| Parameters | Context |
| --- | --- |
| 285B total / 17B active | 1M tokens |

---

Advancing Frontier Agentic Models on Domestic Chips and Frameworks.

- **8,192 Ascend 910C chips + MindSpore training framework**
- **285B total parameters / 17B activated parameters per token**, built for agentic coding and long-horizon complex agent tasks, with native 1M context.

## Serving with ModelSphere

Download to a target GPU/NPU node under \`/data/model\`. Once complete, \`model-store-agent\` labels the node \`model.modelsphere.dev/<key>=ready\` so deployments automatically schedule onto nodes with local weights.`,
};

let demoItems: ModelFileItem[] = [
  {
    id: "rg-member/xing4.1-preview",
    key: "xing4.1-preview",
    name: "xing4.1-preview",
    source: "ModelScope/XingChen-AGI/Xing4.1-Preview",
    sourceType: "modelscope",
    node: "rg-member",
    state: "downloading",
    file: { state: "absent" },
    eligible: false,
    relPath: "xing4.1-preview",
    rootDir: "/data/model",
    fullPath: "/data/model/xing4.1-preview",
    sizeBytes: 0,
    downloadedBytes: 218_000_000_000,
    expectedBytes: 573_206_000_000,
    fileCount: 42,
    message: "downloading into /data/model/.staging/xing4.1-preview",
    createdAt: "2026-12-09T00:58:13Z",
    updatedAt: new Date().toISOString(),
  },
  {
    id: "rg-member/qwen2.5-1.5b-instruct-q4_k_m",
    key: "qwen2.5-1.5b-instruct-q4_k_m",
    name: "qwen2.5-1.5b-instruct-q4_k_m",
    source: "ModelScope/Qwen/Qwen2.5-1.5B-Instruct-GGUF",
    sourceType: "modelscope",
    node: "rg-member",
    state: "ready",
    file: { state: "ready" },
    eligible: true,
    relPath: "qwen2.5-1.5b-instruct-q4_k_m",
    rootDir: "/data/model",
    fullPath: "/data/model/qwen2.5-1.5b-instruct-q4_k_m",
    format: "gguf",
    sizeBytes: 1_116_691_496,
    downloadedBytes: 0,
    expectedBytes: 0,
    fileCount: 2,
    message: "1 gguf file(s) present",
    createdAt: "2026-12-07T18:09:42Z",
    updatedAt: "2026-12-07T18:09:42Z",
  },
  {
    id: "ascend-910b4-01/qwen32",
    key: "qwen32",
    name: "qwen32",
    source: "Local",
    sourceType: "local",
    node: "ascend-910b4-01",
    state: "ready",
    file: { state: "ready" },
    eligible: true,
    relPath: "qwen32",
    rootDir: "/data/model",
    fullPath: "/data/model/qwen32",
    format: "safetensors",
    sizeBytes: 65_400_000_000,
    downloadedBytes: 0,
    expectedBytes: 0,
    fileCount: 19,
    message: "all safetensors shards verified",
    createdAt: "2026-12-05T10:12:00Z",
    updatedAt: "2026-12-05T10:12:00Z",
  },
];

export const demoApi: ModelStoreApi = {
  listModelTasks: async () => [],
  taskAction: async () => { throw new Error("任务操作需要连接真实 Model Store API"); },
  fileAction: async () => { throw new Error("文件核验与预热需要连接真实 Model Store API"); },
  getConfig: async () => ({ ...DEMO_CONFIG, downloaderEnabled: new URLSearchParams(window.location.search).get("downloader") !== "off" }),
  listNodes: async () => DEMO_NODES,
  listModelFiles: async () => {
    // Advance simulated downloading progress gently on each poll.
    demoItems = demoItems.map((it) => {
      if (it.state !== "downloading" || it.expectedBytes <= 0) return it;
      const nextBytes = Math.min(it.expectedBytes, it.downloadedBytes + Math.round(it.expectedBytes * 0.06));
      if (nextBytes >= it.expectedBytes) {
        return { ...it, state: "ready", sizeBytes: it.expectedBytes, downloadedBytes: 0, message: "all safetensors shards verified" };
      }
      return { ...it, downloadedBytes: nextBytes };
    });
    return [...demoItems];
  },
  createModelFile: async (req: CreateModelFileRequest) => {
    const local = req.source === "local";
    const name = local ? req.name || suggestSubdir(req.localPath || "") : req.targetSubdir || "";
    const rootDir = local ? "" : req.targetDir || "";
    const fullPath = local ? req.localPath || "" : `${rootDir}/${name}`;
    const key = previewLabelKey(name);
    const providerLabel = req.source === "modelscope" ? "ModelScope" : "Hugging Face";
    for (const node of req.nodes) {
      const id = `${node}/${key}`;
      demoItems = [
        {
          id,
          key,
          name,
          source: local ? "Local (手动添加)" : `${providerLabel}/${req.repo}`,
          sourceType: local ? "local-registered" : req.source,
          node,
          state: local ? "ready" : "downloading",
          file: { state: "unknown" },
          eligible: false,
          relPath: name,
          rootDir,
          fullPath,
          sizeBytes: 0,
          downloadedBytes: local ? 0 : Math.round((req.sizeBytes || 20_000_000_000) * 0.08),
          expectedBytes: local ? 0 : req.sizeBytes || 20_000_000_000,
          fileCount: 0,
          message: local ? "外部目录已注册（演示）" : `downloading into ${rootDir}/.staging/${name}`,
          createdAt: new Date().toISOString(),
          updatedAt: new Date().toISOString(),
        },
        ...demoItems.filter((it) => it.id !== id),
      ];
    }
  },
  deleteModelFile: async (node, key) => {
    demoItems = demoItems.filter((it) => !(it.node === node && it.key === key));
  },
  batchDelete: async (targets) => {
    const set = new Set(targets.map((t) => `${t.node}/${t.key}`));
    demoItems = demoItems.filter((it) => !set.has(it.id));
  },
  getModelReferences: async (node, key) => ({
    node,
    key,
    inUse: false,
    serviceReferences: 0,
    pods: [],
  }),
  getAgentLogs: async (node) => ({
    node,
    pod: `model-store-agent-${node}`,
    container: "agent",
    agentStatus: "Ready",
    lines: 2,
    logs: `[demo] agent ready on ${node}\n[demo] watching ModelTask & NodeModel updates`,
  }),
  retryModelFile: async (node, key) => {
    demoItems = demoItems.map((it) =>
      it.node === node && it.key === key ? { ...it, state: "downloading", message: "retrying download" } : it,
    );
  },
  searchHub: async ({ source, q, quant }) => {
    const needle = (q || "").trim().toLowerCase();
    const quantNeedle = quant && quant !== "all" ? quant.toLowerCase() : "";
    const filtered = DEMO_HUB_MODELS.map((m) => ({ ...m, source, url: source === "huggingface" ? `https://huggingface.co/${m.id}` : m.url })).filter((m) => {
      const hay = `${m.id} ${m.architecture || ""} ${m.task || ""}`.toLowerCase();
      if (needle && !hay.includes(needle)) return false;
      if (quantNeedle && !hay.includes(quantNeedle)) return false;
      return true;
    });
    return { source, page: 1, pageSize: 15, total: filtered.length, items: filtered };
  },
  fetchHubReadme: async (source, repo): Promise<HubReadmeResponse> => ({
    source,
    repo,
    url: source === "modelscope" ? `https://modelscope.cn/models/${repo}` : `https://huggingface.co/${repo}`,
    readme:
      DEMO_READMES[repo] ??
      `# ${repo}\n\n演示模式 README 预览。实际集群中由 \`model-stored\` 服务端代理拉取上游仓库的 \`README.md\`。`,
  }),
};
