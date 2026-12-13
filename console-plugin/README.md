# Model Store 控制台

模型列表分别显示实际文件状态、调度资格和最近的 ModelTask。筛选按文件状态进行，任务栏展示服务端任务 ID、类型、阶段和进度；任务历史保留已移除文件对应的任务。

添加本地目录会提交核验，不能仅凭路径登记认定文件就绪。添加时可选择预热，已有模型也可请求或释放预热需求。释放只清除预热需求，服务或策略需求仍可能保留调度资格。只有服务端确认具备调度资格且当前没有活动任务时，才提供部署入口。

重试和取消通过任务 ID 操作。删除正在下载的模型时，服务端先请求取消活动任务，再执行磁盘清理，历史任务记录保留。单独取消当前任务不会提交删除请求。外部注册目录只移除登记与标签；批量选择包含外部目录时，整个批次仅注销记录。

接口使用 `GET /model-tasks`、`POST /model-tasks/{name}/retry`、`POST /model-tasks/{name}/cancel`、`POST /model-files/{node}/{key}/verify` 和 `POST /model-files/{node}/{key}/prewarm`。`DELETE /model-files/{node}/{key}/prewarm` 释放预热需求。添加请求可携带 `prewarm`。

静态检查：在本目录运行 `npm ci`、`npm run typecheck`、`npm run build` 和 `helm lint --strict .`。真实页面验收须在获授权的 Console 入口通过 agent-browser 完成；preview 不支持新任务操作，不能替代真实服务验收。
