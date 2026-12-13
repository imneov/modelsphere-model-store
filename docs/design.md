# model-store 设计文档

## 1. 背景与目标

在 ModelSphere 集群中，大语言模型权重通常以本地盘 `hostPath`（如 `/data/model/<model>` 或 `/mnt/disk0/models/<model>`）挂载给推理引擎。在没有节点模型感知能力时：

1. 部署前无法得知哪些节点已具备完整模型权重，容易调度到无权重的节点导致 `FailedMount` 或 `Init:CrashLoopBackOff`；
2. 推理服务弹性扩容时，新副本可能落到无权重的节点；
3. 缺少统一的节点模型下载、进度追踪和清理机制。

`model-store` 作为 ModelSphere 生态的独立组件，负责节点级模型权重文件的全生命周期管理：

- **文件观测与调度发布**：扫描配置的本地模型目录，将文件完整性记录到 `NodeModel.status.models[].file`，结合 `spec.demands` 计算调度资格，满足条件才发布本节点的 `ready` Label。
- **任务执行**：通过集群级 `ModelTask` 记录下载、校验和删除操作的状态、进度与历史。下载在**用户配置模型目录内的 `.staging/` 子目录**执行，校验后原子 rename。旧的标签驱动入口保留兼容，新 API 使用任务。

## 2. 架构设计

```text
                       ┌───────────────────────────────────────────────┐
                       │                  Kubernetes                   │
                       │                                               │
  swiss / scheduler ───┼──► Node Labels (model.modelsphere.dev/<key>)  │
  Console / API     ───┼──► NodeModel CR (per-node, OwnerRef -> Node)  │
  Console / Ops     ───┼──► ModelTask + ModelSource + spec.demands    │
                       └───────────────────────▲───────────────────────┘
                                               │
                                    Patch own Node & NodeModel
                                    Watch NodeModel & ModelTask
                                               │
                       ┌───────────────────────┴───────────────────────┐
                       │        model-store-agent (DaemonSet)          │
                       │                                               │
                       │  1. Scanner + fsnotify Watcher (debounce)     │
                       │     └─ CompletenessChecker (safetensors/bin/  │
                       │        gguf/marker/temp/stability)            │
                       │  2. Reconciler                                │
                       │     └─ Process tasks; merge disk + demand     │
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
- 单个 DaemonSet 完成节点文件观测、任务执行和调度标签发布；
- 磁盘事件与状态更新本地闭环，延迟低、无额外网络跳转；
- Agent 对账时只修改自身节点的 `model.modelsphere.dev/*` 前缀标签。

## 3. 标签规范与状态机

### 3.1 Label Key 规范
- Prefix：`model.modelsphere.dev`（默认，可配置），完整 Key 为 `model.modelsphere.dev/<key>`。
- K8s Label Key 仅允许一个 `/` 且 `<key>` 最长 63 字符、仅含 `[A-Za-z0-9-_.]` 且首尾为字母数字。
- 编码规则由共享包 [`pkg/labelkey`](../pkg/labelkey/labelkey.go) 实现（`model-store` 与 `swiss` 共用）：
  - 相对 `modelDir` 的路径（如 `qwen32`、`glm-5.3-flash`）若不含 `/`、合法且 ≤ 63 字符，直接原样作为 `<key>`；
  - 含 `/`（如 `Qwen/Qwen2.5-72B-Instruct`）、非法字符或超长时，规范化并截断前缀（≤ 54 字符）+ `-` + `sha256(relPath)[:8]`。

### 3.2 文件状态、任务状态与调度标签

三个维度分别记录：

| 位置 | 语义 |
|---|---|
| `NodeModel.status.models[].file` | `ready`、`incomplete`、`absent`、`unknown`，描述实际文件；附带检查消息。 |
| `ModelTask.status` | `pending`、`running`、`verifying`、`succeeded`、`failed`、`cancelled`，描述一次操作；下载在临时目录校验和提升期间可进入 `verifying`。 |
| `NodeModel.status.models[].scheduling` | `eligible` 和可选 `graceUntil`，描述当前发布资格。 |
| `Node` Label | 新流程仅以 `model.modelsphere.dev/<key>=ready` 表示可用于调度；没有标签不代表文件缺失。 |

`ModelTask.spec` 包含 `nodeName`、`modelKey`、`type`、绝对 `path`，以及可选
`sourceRef`、`retryOf`。除 `cancelRequested` 外不可修改；状态通过独立
`status` 子资源写入。重试创建新任务，保留旧任务结果。同模型或同物理目录的
操作串行，不同模型可独立推进；HTTP API 对冲突操作返回 `409`，删除可以请求
取消此前冲突任务。下载并发仍受 `downloader.maxConcurrent` 限制。

兼容层继续识别旧的 `pending`、`downloading`、`deleting` 标签，并保留旧状态
字段和相应观测标签；这些值不是新 API 的任务入口，也不是调度匹配值。

### 3.3 防误删与异常收敛规则
1. **删除标签不删除文件**：文件完整且需求仍有效时，下一次对账补回 `ready`；无需求时撤销标签而保留文件。旧标签驱动下载仍支持移除其动作标签以取消下载；任务下载使用 `cancelRequested`。
2. **文件被手工删除**：扫描后撤销对应调度标签；普通发现项可从库存消失，显式注册项保留并报告 `absent`。外部路径不可见或遇到读取错误时报告 `unknown`，不会按人工声明视为 ready。可通过同路径额外挂载或 `hostRootPath` 提供可见性，状态始终保留原始主机路径。
3. **节点被删除**：`NodeModel` CR 通过 `metadata.ownerReferences` 指向对应的 `v1/Node`（含 UID）且**不设 Finalizer**，节点删除时由 K8s 内置 GC 级联清理该资源。
4. **`NodeModel` CR 被误删**：Agent 可以重建库存，但已删除的 `spec.registeredPaths` 和 `spec.demands` 不会从磁盘自动恢复，需由原写入方重新提交。
5. **Agent 重启恢复**：根据未终结的 `ModelTask` 重新推进任务，下载复用已有完整目标或继续处理 staging。旧的 `downloading` 标签恢复仍兼容。取消下载不删除已完成文件；受管删除任务先撤销调度标签，再清理指定目标及其 staging，不跨所有 modelDirs 删除同名目录。外部注册只取消注册，不删盘。

### 3.4 调度需求与宽限期

`NodeModel.spec.demands[<key>]` 的以下任一条件可以令完整文件具备调度资格：

- `serviceReferences > 0`：仍有服务引用；
- `deploymentPlanned: true`：部署计划需要；
- `prewarmRequested: true`：显式预热请求；
- `wakeOnDemand: true`：调用方保留按需唤醒所需的调度资格。

服务和部署集成负责写入自己的需求字段；目前 Agent 不自动统计服务引用。
这些字段表达调度需求，本身不创建下载任务或启动服务。API 预热操作只修改
`prewarmRequested`，不覆盖其他来源的需求。`evict: true` 撤销调度资格，但不删盘。

`config.labelGracePeriod` 为非负时长，默认 `0s`。最后一个有效需求撤销后，
原先具备资格且已有 ready 标签的完整文件可以保留到 `scheduling.graceUntil`。
到期在下一次对账时撤销标签，周期由扫描间隔和资源事件决定。新需求会解除旧
宽限期限；文件不完整、驱逐或删除不适用宽限期。显式预热示例见
[README](../README.md#2-download-and-request-prewarming)。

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
下载任务指定 `sourceRef` 时，按该名称精确读取 `ModelSource`，不回退其他来源。
未指定时按顺序解析来源，旧标签下载也使用此顺序：
1. **`ModelSource` CR**（`model.modelsphere.dev/v1alpha1`）：按 `metadata.name == <key>` 或 `spec.labelKey == <key>` 查找；
2. **ConfigMap 静态 `sources` 映射**；
3. **`model-catalog` 索引**（支持 `index-v2.json` 和 `index.json`）：按 `model.name` 或 `labelkey.Encode(dirName)` 匹配，默认转为 `hf://` 或配置的首选源（如 `ms://`）。

自定义 `ModelSource` 的 `targetDir` 必须在 Agent 配置的 `modelDirs` 中，
`targetSubdir` 必须是安全相对路径且编码后匹配 `modelKey`；拼接后的最终路径
必须与任务 `path` 一致。私有源通过 `authSecretRef` 指向 Secret，不能把任意
HTTP URL 当作已支持的下载协议。`stage://` 源目录必须挂载进 Agent；
`ms://`、`hf://`、`s3://` 需要镜像内安装对应 CLI。

### 5.3 Fetcher 协议支持
| 协议前缀 | 实现方式 | 适用场景 |
|---|---|---|
| `ms://org/repo` | 调用 `modelscope download` CLI | 国内 ModelScope 拉取（断点续传） |
| `hf://org/repo` | 调用 `hf download` / `huggingface-cli download` | HuggingFace / 镜像站拉取 |
| `stage:///shared/path` | 原生文件拷贝 | 从已挂载的共享存储（NFS/Lustre）复制到本地 NVMe |
| `s3://bucket/prefix` | 调用 `aws s3 cp --recursive` | 企业内部对象存储中转 |

### 5.4 CRD 安装与升级

`NodeModel`、`ModelSource`、`ModelTask` 均为集群级 CRD，定义位于
`deploy/helm/model-store/crds/`。首次 Helm install 安装 CRD；后续 Helm upgrade
不会更新该目录，必须先执行：

```bash
kubectl apply -f deploy/helm/model-store/crds/
helm upgrade model-store ./deploy/helm/model-store \
  -n modelsphere-system --reuse-values
```

Agent/API 镜像与 CRD 使用同版本构建，并升级 API chart 的任务资源权限。
缺少新 CRD 或仍使用旧 NodeModel schema 会导致任务不可用或新字段被裁剪。
首次安装与可运行的任务、需求示例见 [README](../README.md#install)。

## 6. 与 `swiss` 部署流程配合

`swiss` 在 `compose` 阶段根据 `model.localPath` 与配置的 `modelDirs` 调用 `labelkey.FromLocalPath` 计算 `<key>`，通过现有的 `compose.AndTerms` 向 `affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms` 注入：

```yaml
- key: model.modelsphere.dev/<key>
  operator: In
  values:
    - ready
```

同时可读取集群内符合 GPU 型号且带有 `model.modelsphere.dev/<key>=ready` 的节点列表（以及 `NodeModel` CR 明细），在部署前执行 Preflight 检查。
