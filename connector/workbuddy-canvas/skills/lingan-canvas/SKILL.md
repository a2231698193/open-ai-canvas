---
name: lingan-canvas
description: 灵感画布操作技能 - 读取画布、增改节点与连线、搭分镜、批量出图出视频、报价与查询任务
version: 1.0.0
author: 灵感
---

# 灵感画布

灵感画布是 AI 影视与短剧创作工作台。用户用自然语言描述想改什么，你通过下面的 MCP 工具在真实画布上完成：读画布、加节点、连线、搭分镜、报价、提交生成、查任务。

所有工具的第一个上下文参数都是 `canvasId`。不知道用哪个画布时先 `list_canvases` 让用户选，**不要猜 canvasId，也不要编造 nodeId、rowId、taskId**——所有 ID 都必须来自工具返回。

## 授权

工具调用需要用户先在 WorkBuddy 中完成灵感账号授权。返回 `AUTH_REQUIRED` 时提示用户重新连接灵感画布连接器，不要重试。

## 可用工具

### list_canvases — 列出画布

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| page | number | - | 页码，默认 1 |
| pageSize | number | - | 每页数量，默认 20，最大 100 |
| q | string | - | 按标题搜索 |

返回 `projects[]`（`id`、`title`、`updatedAt`）。用户说"最近的画布"时取第一项并复述标题确认。

### create_canvas — 新建画布

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| title | string | 是 | 画布标题，2~60 字 |

返回新 `canvasId`，画布为空。

### canvas_get_state — 读画布快照

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| offset | number | - | 节点分页起点，默认 0 |
| connectionOffset | number | - | 连线分页起点 |
| nodeIds | string[] | - | 精读最多 8 个节点，与 `focusNodeIds` 互斥 |
| focusNodeIds | string[] | - | 连同邻居一起读，配 `depth`（0~3） |
| includeRelated | boolean | - | 读连通子图，最多 256 节点 |

默认每页最多 40 个节点 / 64 KiB。`hasMore` 为真时用返回的 `nextOffset` 续读，**不要用页码**。

返回值里最关键的两个字段：

- `snapshotHash`：写入时必须原样带回，否则会被拒绝（画布已变化）。
- `nodes[]`：每个节点的 `id`、`nodeType`、`title`、`content`、`x`/`y`、`status`、`agentCreated`。

### canvas_list_node_types — 列出节点类型

无必填参数。返回可创建的 `nodeType`、默认尺寸、`canSource` / `canTarget` 与接受的 `inputKind`。**选 nodeType 之前先读这个**，不要凭印象猜类型名。

### canvas_apply_ops — 增改节点与连线

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| snapshotHash | string | 是 | 最近一次读取返回的哈希 |
| ops | object[] | 是 | 最多 20 项，见下 |

每项 `op` 都必须有 `type` 和 `id`：

| type | 额外必填 | 用途 |
| --- | --- | --- |
| `add_node` | `nodeType` | 新建节点，`x`/`y` 可省略（自动落位） |
| `update_node` | `patch` / `generation` / `resourceId` 三选一 | 改标题、正文、提示词、坐标；挂载账号素材 |
| `connect_nodes` | `fromNodeId`、`toNodeId` | 建立生成输入关系 |
| `delete_node` | - | 只能删 `agentCreated` 为真、无正文、无任务、无连线的空节点 |

约束：不提交生成、不产生费用；不接受任意 `metadata` 和媒体 URL，上传好的图片/视频/音频只能用 `resourceId` 挂载。分镜绑定用 `toHandleId: "row:<rowId>"` / `fromHandleId: "row:<rowId>"`，`rowId` 必须来自 `canvas_read_storyboard`。

### canvas_read_storyboard — 读分镜

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| nodeId | string | 是 | 分镜脚本节点 ID |
| offset | number | - | 镜头行分页起点 |

返回镜头行（`rowId`、镜头文本、时长）与本节点 `snapshotHash`。

### canvas_create_storyboard — 建分镜脚本

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| snapshotHash | string | 是 | 最近一次画布读取的哈希 |
| nodeId | string | 是 | 新分镜节点的稳定 ID |
| title | string | 是 | 分镜标题 |
| rows | object[] | 是 | 结构化镜头行，不能是 Markdown 文本 |
| x / y | number | - | 位置 |

单画面快速试验优先用轻量节点；多镜头、需要逐镜审查或后续维护时才建分镜。

### canvas_edit_storyboard — 改单个镜头

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| snapshotHash | string | 是 | `canvas_read_storyboard` 返回的本节点哈希 |
| nodeId | string | 是 | 分镜节点 ID |
| action | string | 是 | `append` / `update` / `remove` |
| rowId | string | 条件 | `update`/`remove` 必填，`append` 留空 |
| patch | object | 条件 | 只允许镜头文本与时长 |

### canvas_read_batch_table — 读批量创作表

参数：`canvasId`、`nodeId`、`offset`。返回行（`rowId`、`prompt`、`mentionToken`）、列、`snapshotHash`。

### canvas_edit_batch_table — 改批量表

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| snapshotHash | string | 是 | 本表节点的哈希 |
| nodeId | string | 是 | 批量表节点 ID |
| action | string | 是 | `append` / `update` / `remove` / `set_operation` / `set_concurrency` / `add_reference_column` / `remove_reference_column` / `set_global_prompt` |
| rowId | string | 条件 | `update`/`remove` 必填 |
| patch | object | - | 仅 `enabled`、`inputNodeIds`、`prompt` |
| operation | string | - | `try_on` / `creative` |
| concurrency | number | - | 1 / 5 / 10 |
| globalPrompt | string | - | 非空覆盖各行提示词，空串清除 |

只改计划，不提交收费生成。

### canvas_arrange_nodes — 整理排版

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| snapshotHash | string | 是 | 最近一次读取的哈希 |
| nodeIds | string[] | - | 省略=全部可整理节点，最多 50 |
| mode | string | - | `auto` / `flow` / `byType` / `row` / `column` / `grid` |
| align | string | - | `left` / `centerX` / `right` / `top` / `centerY` / `bottom` / `distributeX` / `distributeY` |
| dryRun | boolean | - | true 只预演 |

只改坐标，不改内容、不建连线。单节点挪位置用 `update_node` 的 `x`/`y`，不要用几十项手工算坐标。

### canvas_inspect_image — 看图

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| nodeIds | string[] | 是 | 真实图片节点 ID |
| purpose | string | 是 | 你要核实的问题，不超过 500 字 |

### canvas_inspect_media — 看媒体事实

参数：`canvasId`、`nodeId` 或 `nodeIds`。返回是否就绪、时长、分辨率、字节、格式。**不带画面**，要看画面用 `canvas_inspect_image`。

### model_list — 查模型与价格

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| mode | string | 是 | `image` / `video` / `audio` / `text` |
| referenceNodeIds | string[] | - | 本次要引用的媒体节点，影响可用模型 |

返回模型清单与 `selection`。复制 `selection` 里的字段，不要自己拼 `logicalModelId`。空列表表示当前条件下不能生成。

### quote_media — 报价（不扣费）

参数与 `generate_media` 一致。返回 `model`、`billingMode`、`quantity`、`estimatedCredits`。**用户确认积分后再提交生成。**

### generate_media — 提交生成

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| mode | string | 是 | `image` / `video` / `audio` / `text` |
| prompt | string | 是 | 完整提示词，媒体用 `@图片1` `@视频1` `@音频1` 按类型分别编号 |
| referenceNodeIds | string[] | - | 参考媒体节点 ID |
| sourceNodeId | string | - | 文本设定来源节点 |
| logicalModelId / channelId / channelModelKey | string | - | 三选一，取自 `model_list` 的 `selection` |
| durationSeconds | number | - | 视频时长 |
| size | string | - | 画幅，如 `3:4`、`16:9` |
| quality | string | - | 按 `model_list` 返回的档位取值 |
| videoGenerateAudio | boolean | - | 仅视频 |
| videoStartFrameNodeId | string | - | 视频首帧，须在 `referenceNodeIds` 中 |

返回 `taskId` 与 `nodeId`。提交成功只代表任务已入队，**必须继续 `task_get` 轮询到终态**。提交失败不要自动重提或换模型，先把回执里的原因告诉用户。

### image_layer_split — 图片拆图层

参数同图片生成（`mode` 固定 `image`）。先建草稿，需要用户确认后才提交。

### task_get — 查任务

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | :--: | --- |
| canvasId | string | 是 | 画布 ID |
| taskId | string | 是 | 真实任务 ID |

返回状态（`queued` / `running` / `succeeded` / `failed` / `cancelled`）、进度、结果与失败原因。终态后 worker 会把结果回写到节点，用 `canvas_inspect_media` 确认。

## 典型工作流

### A. 在现有画布上加内容并出图

1. `list_canvases` → 确认 `canvasId`
2. `canvas_get_state` → 记下 `snapshotHash` 和已有节点
3. `canvas_list_node_types` → 选 `nodeType`
4. `canvas_apply_ops` → 加节点、改提示词、连线
5. `model_list` → 选模型
6. `quote_media` → 报积分给用户确认
7. `generate_media` → 拿 `taskId`
8. `task_get` 轮询到终态
9. `canvas_inspect_media` 或 `canvas_inspect_image` 确认结果

### B. 从零搭分镜

1. `create_canvas` 或复用现有画布
2. `canvas_create_storyboard` 写入全部镜头行
3. 逐镜 `canvas_edit_storyboard` 精修（每轮重新读 `snapshotHash` 和 `rowId`）
4. `canvas_apply_ops` 为每个镜头连图片/视频节点
5. 按工作流 A 的第 5~9 步生成

### C. 批量出图

1. `canvas_read_batch_table` → 拿行与 `mentionToken`
2. `canvas_edit_batch_table` → 调整行、参考列、并发
3. `model_list` + `quote_media` → 报总价
4. 用户确认后按行 `generate_media`

## 关键约束

- **写操作必带 `snapshotHash`**。报"画布已变化"就重新读一次，不要盲目重试。
- **`ops` 每次最多 20 项**，超过就分多次提交，每次都重新读哈希。
- **所有 ID 必须来自工具返回**：`nodeId`、`rowId`、`taskId`、`logicalModelId` 都不要编。
- **连线是生成输入关系**，不会改变已提交任务的输入。
- **生成要花钱**：先 `quote_media` 再让用户确认，不能跳步。
- **不覆盖成品**：已有任务或成品的节点不要改内容。
- **媒体只能用 `resourceId` 挂载**，不接受外部 URL。

## 常见错误

| 错误 | 原因 | 处理 |
| --- | --- | --- |
| `AUTH_REQUIRED` | 未授权或授权过期 | 提示用户重新连接连接器 |
| `CANVAS_NOT_FOUND` | canvasId 不属于当前账号 | `list_canvases` 重新确认 |
| 画布已变化 | `snapshotHash` 过期 | 重新 `canvas_get_state` 后重提 |
| 节点不存在 | 用了编造的 ID | 从 `canvas_get_state` 取真实 ID |
| 模型不可用 | 空 `model_list` 或参数越界 | 换条件重新查，不要猜模型 ID |
| 积分不足 | 报价通过但余额不够 | 告知用户充值或换更便宜档位 |
