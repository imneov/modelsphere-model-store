# model-store 设计文档

## 1. 背景与目标

在 ModelSphere 集群中，大语言模型权重通常以本地盘 `hostPath`（如 `/data/model/<model>` 或 `/mnt/disk0/models/<model>`）挂载给推理引擎。在没有节点模型感知能力时：

1. 部署前无法得知哪些节点已具备完整模型权重，容易调度到无权重的节点导致 `FailedMount` 或 `Init:CrashLoopBackOff`；
2. 推理服务弹性扩容时，新副本可能落到无权重的节点；
3. 缺少统一的节点模型下载、进度追踪和清理机制。

`model-store` 作为 ModelSphere 生态的独立组件，负责节点级模型权重文件的全生命周期管理：

- **阶段 1（发现、完整性校验、打标、调度配合）**：扫描配置的本地模型目录，基于元数据完成快速完整性判定，将模型状态同步到本节点 **Node Label**（供调度器 `nodeAffinity` 筛选）与 **`NodeModel` CR**（供 `swiss` 预检和 Console 展示）。
- **阶段 2（标签驱动的模型下载与显式清理）**：监听本节点 `model.modelsphere.dev/<key>=pending` 标签，解析模型下载源（`ModelSource` CR / 静态配置 / `model-catalog`），在**用户配置的模型目录内的 `.staging/` 子目录**完成下载与完整性校验，原子 rename 生效后自动收敛为 `ready`；支持显式 `deleting` 标签清理磁盘。

## 2. 架构设计

```text
                       ┌───────────────────────────────────────────────┐
                       │                  Kubernetes                   │
                       │                                               │
  swiss / scheduler ───┼──► Node Labels (model.modelsphere.dev/<key>)  │
  Console / API     ───┼──► NodeModel CR (per-node, OwnerRef -> Node)  │
  Console / Ops     ───┼──► ModelSource CR / ConfigMap / model-catalog │
                       └───────────────────────▲───────────────────────┘
                                               │
                                    Patch own Node & NodeModel
                                    Watch own Node labels
                                               │
                       ┌───────────────────────┴───────────────────────┐
                       │        model-store-agent (DaemonSet)          │
                       │                                               │
                       │  1. Scanner + fsnotify Watcher (debounce)     │
                       │     └─ CompletenessChecker (safetensors/bin/  │
                       │        gguf/marker/temp/stability)            │
                       │  2. Reconciler                                │
                       │     └─ Merge disk + download + intent state   │
                       │     └─ JSON Patch own Node labels             │
                       │     └─ Upsert NodeModel CR (OwnerRef=Node)    │
                       │  3. Download Manager                          │
                       │     └─ Source Resolver (CR -> Config -> Cat)  │
                       │     └─ Fetcher (ms://, hf://, stage://, s3://)│
                       │     └─ <modelDir>/.staging/<relPath> -> rename│
                       └───────────────────────┬───────────────────────┘
                                               │ hostPath (rw)
                       ┌───────────────────────┴───────────────────────┐
                       │  Node Local Disk: <modelDir> (e.g. /data/model)│
                       │    ├── .staging/   (同盘临时下载目录 & 锁)      │
                       │    ├── qwen32/                                │
                       │    └── ds-flash/                              │
                       └───────────────────────────────────────────────┘
```

### 为什么不单起中心 Controller？
由 DaemonSet Agent 直接维护**自己所在节点**的 Label 和同名 `NodeModel` CR：
- 部署最轻（单个 DaemonSet 即可完成阶段 1 + 阶段 2）；
- 磁盘事件与状态更新本地闭环，延迟低、无额外网络跳转；
- 配合只允许操作自身 `model.modelsphere.dev/*` 前缀标签，逻辑隔离清晰。

## 3. 标签规范与状态机

### 3.1 Label Key 规范
- Prefix：`model.modelsphere.dev`（默认，可配置），完整 Key 为 `model.modelsphere.dev/<key>`。
- K8s Label Key 仅允许一个 `/` 且 `<key>` 最长 63 字符、仅含 `[A-Za-z0-9-_.]` 且首尾为字母数字。
- 编码规则由共享包 [`pkg/labelkey`](../pkg/labelkey/labelkey.go) 实现（`model-store` 与 `swiss` 共用）：
  - 相对 `modelDir` 的路径（如 `qwen32`、`glm-5.3-flash`）若不含 `/`、合法且 ≤ 63 字符，直接原样作为 `<key>`；
  - 含 `/`（如 `Qwen/Qwen2.5-72B-Instruct`）、非法字符或超长时，规范化并截断前缀（≤ 54 字符）+ `-` + `sha256(relPath)[:8]`。

### 3.2 Label Value 状态机

| Value | 语义 | 写入方 |
|---|---|---|
| `pending` | 请求在本节点下载该模型 | 用户 / Console |
| `downloading` | 正在下载到 `<modelDir>/.staging/<relPath>` | Agent |
| `ready` | 本地模型完整可用（**部署调度唯一匹配值**） | Agent |
| `incomplete` | 本地目录存在但文件不全或仍在写入 | Agent |
| `failed` | 下载失败（详细错误在 `NodeModel.status` 中） | Agent |
| `deleting` | 显式请求删除该节点上的模型文件 | 用户 / Console |

### 3.3 防误删与异常收敛规则
1. **删除标签 ≠ 删除磁盘文件**：若 `ready` 模型的标签被误删，绝不删盘，下一次扫描会自动补回 `ready`；若 `downloading` 时标签被移除，则视为**取消下载**并清理 `.staging` 临时目录。
2. **文件被运维手工删除**：扫描发现目录消失且无活跃下载任务时，自动移除节点上对应的 `ready` / `incomplete` 标签，并从 `NodeModel.status.models` 中剔除。
3. **节点被删除**：`NodeModel` CR 通过 `metadata.ownerReferences` 指向对应的 `v1/Node`（含 UID）且**不设 Finalizer**，节点删除时由 K8s 内置 GC 自动级联清理，绝无孤儿残留。
4. **`NodeModel` CR 被误删**：`NodeModel` 仅作为磁盘与下载状态的观测镜像（Status Projection），Agent 下一次对账会自动重建。
5. **Agent 重启恢复**：启动时若检测到节点标签仍为 `downloading`，自动检查目标目录与 `.staging`——目标已完整则修正为 `ready`，否则自动恢复/续传下载。

## 4. 模型完整性校验（阶段 1）

只读取文件系统元数据（`stat`）和极小的 JSON 索引文件，不读取数百 GB 权重内容：

1. 若目录存在临时后缀文件（`.part`、`.tmp`、`.downloading`、`.aria2`）或最近 `requireStableWindow` 内文件 mtime/size 仍在变化 → `incomplete`；
2. **显式标记**：存在 `.model-ready` 文件 → `ready`（兼容特殊或非标准模型）；
3. **Safetensors 分片模型**：存在 `config.json` + `model.safetensors.index.json` → 解析 `weight_map` 去重后的全部 shard 文件，逐一校验存在且 `size > 0`；全部满足 → `ready`，缺片 → `incomplete`；
4. **单文件 Safetensors 模型**：存在 `config.json` 且至少有一个 `size > 0` 的 `*.safetensors` → `ready`；
5. **PyTorch Bin 模型**：存在 `config.json` + `pytorch_model.bin.index.json`（校验全部分片）或 `pytorch_model.bin`（`size > 0`）→ `ready`；
6. **GGUF 模型**：存在至少一个 `size > 0` 的 `*.gguf` → `ready`；
7. 其余目录（有部分文件但未满足上述条件）→ `incomplete`；纯空目录忽略或标 `incomplete`（按配置）。

## 5. 下载与同盘 Staging（阶段 2）

### 5.1 同盘临时目录约束
- 临时目录严格位于**目标模型目录内部**：`<targetModelDir>/.staging/<relPath>`；
- 文件锁位于 `<targetModelDir>/.staging/.locks/<key>.lock`；
- 扫描器自动跳过 `.` 开头的隐藏目录（如 `.staging`）及 `lost+found`。
- 保证临时文件与最终落盘目录在**同一块挂载盘**：既不会撑爆容器根文件系统，也能在下载完成后通过 `os.Rename` 实现 O(1) 原子生效。

### 5.2 模型源解析优先级
当节点被打上 `model.modelsphere.dev/<key>=pending` 时，按顺序解析来源：
1. **`ModelSource` CR**（`model.modelsphere.dev/v1alpha1`）：按 `metadata.name == <key>` 或 `spec.labelKey == <key>` 查找；
2. **ConfigMap 静态 `sources` 映射**；
3. **`model-catalog` 索引**（支持 `index-v2.json` 和 `index.json`）：按 `model.name` 或 `labelkey.Encode(dirName)` 匹配，默认转为 `hf://` 或配置的首选源（如 `ms://`）。

### 5.3 Fetcher 协议支持
| 协议前缀 | 实现方式 | 适用场景 |
|---|---|---|
| `ms://org/repo` | 调用 `modelscope download` CLI | 国内 ModelScope 拉取（断点续传） |
| `hf://org/repo` | 调用 `hf download` / `huggingface-cli download` | HuggingFace / 镜像站拉取 |
| `stage:///shared/path` | 原生并发拷贝或 `rsync` | 从共享存储（NFS/Lustre）预热到本地 NVMe |
| `s3://bucket/prefix` | 调用 `aws s3 cp --recursive` 或 `mc mirror` | 企业内部对象存储中转 |

## 6. 与 `swiss` 部署流程配合

`swiss` 在 `compose` 阶段根据 `model.localPath` 与配置的 `modelDirs` 调用 `labelkey.FromLocalPath` 计算 `<key>`，通过现有的 `compose.AndTerms` 向 `affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms` 注入：

```yaml
- key: model.modelsphere.dev/<key>
  operator: In
  values:
    - ready
```

同时可读取集群内符合 GPU 型号且带有 `model.modelsphere.dev/<key>=ready` 的节点列表（以及 `NodeModel` CR 明细），在部署前执行 Preflight 检查。
