package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"yingce/backend/internal/mcp"
	"yingce/backend/internal/model"
	"yingce/backend/internal/oauthserver"
)

// MCP 工具面按"读 → 写 → 生成"分层，名字与画布内 Agent 保持一致：
// 同一件事在网页、Agent 和外部客户端上叫同一个名字，SKILL.md 才不会和实现分叉。

const connectorServerName = "lingan-canvas"

const connectorServerVersion = "1.0.0"

// connectorToolSpec 描述一个对外工具。CanvasTool 非空时，执行直接转发到画布 Agent 的同名工具。
type connectorToolSpec struct {
	Name        string
	Description string
	Scope       string
	ReadOnly    bool
	Schema      map[string]any
	Kind        string
	CanvasTool  string
}

const (
	connectorKindList        = "list_canvases"
	connectorKindCreate      = "create_canvas"
	connectorKindCanvasState = "canvas_state"
	connectorKindCanvasTool  = "canvas_tool"
	connectorKindQuote       = "quote_media"
)

// ConnectorServerInfo 返回 MCP 服务端标识。
func (s *Service) ConnectorServerInfo() (string, string) {
	return connectorServerName, connectorServerVersion
}

// ConnectorTools 返回对外暴露的工具清单。
func (s *Service) ConnectorTools() []mcp.Tool {
	specs := connectorToolSpecs()
	tools := make([]mcp.Tool, 0, len(specs))
	for _, spec := range specs {
		tools = append(tools, mcp.Tool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.Schema,
			Scope:       spec.Scope,
			ReadOnly:    spec.ReadOnly,
		})
	}
	return tools
}

// CallConnectorTool 是 MCP tools/call 的唯一入口：先校验 scope，再按工具种类分发。
func (s *Service) CallConnectorTool(ctx context.Context, userID, scopes, name string, raw json.RawMessage) (any, error) {
	spec, ok := connectorToolSpecs()[name]
	if !ok {
		return nil, &mcp.ToolError{Code: "UNKNOWN_TOOL", Message: "不支持的工具：" + name}
	}
	if !oauthserver.HasScope(scopes, spec.Scope) {
		return nil, &mcp.ToolError{Code: "SCOPE_DENIED", Message: "本次授权不包含 " + spec.Scope + "，请重新连接并授权"}
	}
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, &mcp.ToolError{Code: "INVALID_ARGUMENT", Message: "参数必须是 JSON 对象"}
		}
	}
	result, err := s.dispatchConnectorTool(ctx, spec, userID, args)
	if err != nil {
		return nil, connectorToolError(err)
	}
	return result, nil
}

func (s *Service) dispatchConnectorTool(ctx context.Context, spec connectorToolSpec, userID string, args map[string]any) (any, error) {
	switch spec.Kind {
	case connectorKindList:
		page := connectorIntArg(args, "page", 1)
		pageSize := connectorIntArg(args, "pageSize", 20)
		if page < 1 || pageSize < 1 || pageSize > 100 {
			return nil, BadAuthRequest("分页参数无效：page 从 1 开始，pageSize 不超过 100")
		}
		search, _ := args["q"].(string)
		return s.UserCanvasProjectsPage(userID, page, pageSize, "", strings.TrimSpace(search), "")
	case connectorKindCreate:
		title, _ := args["title"].(string)
		return s.CreateConnectorCanvasProject(userID, title)
	case connectorKindCanvasState:
		return s.connectorCanvasState(userID, args)
	case connectorKindQuote:
		canvasID, err := connectorCanvasID(args)
		if err != nil {
			return nil, err
		}
		return s.CLIQuoteMedia(userID, canvasID, connectorToolArgs(args))
	case connectorKindCanvasTool:
		canvasID, err := connectorCanvasID(args)
		if err != nil {
			return nil, err
		}
		return s.CLICanvasTool(userID, canvasID, spec.CanvasTool, connectorToolArgs(args))
	default:
		return nil, &mcp.ToolError{Code: "UNKNOWN_TOOL", Message: "工具未实现：" + spec.Name}
	}
}

// connectorCanvasState 只在纯分页读取时走 CLICanvasState（额外返回标题与 revision），
// 带 nodeIds / focusNodeIds 的精读与子图读取必须走 Agent 的同名工具，参数语义才完整。
func (s *Service) connectorCanvasState(userID string, args map[string]any) (any, error) {
	canvasID, err := connectorCanvasID(args)
	if err != nil {
		return nil, err
	}
	_, hasNodeIDs := args["nodeIds"]
	_, hasFocus := args["focusNodeIds"]
	if hasNodeIDs || hasFocus {
		return s.CLICanvasTool(userID, canvasID, "canvas_get_state", connectorToolArgs(args))
	}
	return s.CLICanvasState(userID, canvasID, connectorIntArg(args, "offset", 0), connectorIntArg(args, "connectionOffset", 0))
}

// CreateConnectorCanvasProject 只建一张空画布。画布项目原本由网页端创建后同步上来，
// 外部客户端没有入口，这里补上最小可用的一条路径。
func (s *Service) CreateConnectorCanvasProject(userID, title string) (map[string]any, error) {
	title = strings.TrimSpace(title)
	if count := len([]rune(title)); count < 2 || count > 60 {
		return nil, BadAuthRequest("画布标题需要 2~60 个字符")
	}
	project := &model.CanvasProject{
		ID:          newID(),
		UserID:      userID,
		Title:       title,
		PayloadJSON: `{"nodes":[],"connections":[]}`,
		Revision:    1,
	}
	if err := s.repo.CreateCanvasProject(project); err != nil {
		return nil, err
	}
	return map[string]any{
		"canvasId":  project.ID,
		"title":     project.Title,
		"revision":  project.Revision,
		"createdAt": project.CreatedAt,
	}, nil
}

// connectorToolError 把 service 错误投影成模型可读的稳定错误码。
// 5xx 不返回内部文案，避免把仓储或上游细节带进对话。
func connectorToolError(err error) error {
	var appErr *AppError
	if errors.As(err, &appErr) {
		message := strings.TrimSpace(appErr.Message)
		if message == "" {
			message = "工具执行失败"
		}
		switch appErr.Status {
		case 401:
			return &mcp.ToolError{Code: "AUTH_REQUIRED", Message: "授权已失效，请重新连接灵感画布"}
		case 403:
			return &mcp.ToolError{Code: "SCOPE_DENIED", Message: message}
		case 404:
			return &mcp.ToolError{Code: "CANVAS_NOT_FOUND", Message: message}
		case 429:
			return &mcp.ToolError{Code: "RATE_LIMITED", Message: message}
		}
		if appErr.Status >= 500 {
			return &mcp.ToolError{Code: "TOOL_FAILED", Message: "画布服务暂时不可用，请稍后重试"}
		}
		return &mcp.ToolError{Code: "TOOL_FAILED", Message: message}
	}
	return &mcp.ToolError{Code: "TOOL_FAILED", Message: "工具执行失败，请稍后重试"}
}

func connectorCanvasID(args map[string]any) (string, error) {
	value, _ := args["canvasId"].(string)
	value = strings.TrimSpace(value)
	if value == "" {
		return "", &mcp.ToolError{Code: "INVALID_ARGUMENT", Message: "缺少 canvasId；先用 list_canvases 确认"}
	}
	return value, nil
}

// connectorToolArgs 去掉 MCP 层的上下文参数，只把业务参数交给画布工具。
func connectorToolArgs(args map[string]any) json.RawMessage {
	payload := make(map[string]any, len(args))
	for key, value := range args {
		if key == "canvasId" {
			continue
		}
		payload[key] = value
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return json.RawMessage("{}")
	}
	return encoded
}

func connectorIntArg(args map[string]any, key string, fallback int) int {
	value, ok := args[key]
	if !ok {
		return fallback
	}
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return fallback
		}
		return int(parsed)
	default:
		return fallback
	}
}

func connectorSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func connectorString(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func connectorNumber(description string) map[string]any {
	return map[string]any{"type": "number", "description": description}
}

func connectorBoolean(description string) map[string]any {
	return map[string]any{"type": "boolean", "description": description}
}

func connectorStringArray(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func connectorEnum(description string, values ...string) map[string]any {
	items := make([]any, 0, len(values))
	for _, value := range values {
		items = append(items, value)
	}
	return map[string]any{"type": "string", "enum": items, "description": description}
}

func connectorCanvasIDProperty() map[string]any {
	return connectorString("画布 ID，来自 list_canvases 或 create_canvas")
}

func connectorSnapshotProperty(description string) map[string]any {
	return connectorString(description)
}

// connectorCanvasOpSchema 与画布 Agent 的 canvas_apply_ops 保持同一份字段约束。
func connectorCanvasOpSchema() map[string]any {
	properties := map[string]any{
		"type":         connectorEnum("操作类型；新增节点必须写 add_node，nodeType 不能代替本字段", "add_node", "update_node", "connect_nodes", "delete_node"),
		"id":           connectorString("节点或连线的唯一 ID"),
		"nodeType":     connectorString("add_node 必填，取值来自 canvas_list_node_types"),
		"title":        connectorString("节点标题"),
		"content":      connectorString("文本正文或媒体提示词"),
		"patch":        map[string]any{"type": "object", "description": "update_node 的字段补丁，键名按节点能力清单"},
		"generation":   map[string]any{"type": "object", "description": "媒体节点的生成规格：model 或 logicalModelId 二选一，其余用节点字段名"},
		"resourceId":   connectorString("账号资源库里的媒体资源 ID，用于把图片/视频/音频挂到媒体节点"),
		"fromNodeId":   connectorString("连线来源节点 ID"),
		"toNodeId":     connectorString("连线目标节点 ID"),
		"fromHandleId": connectorString("分镜来源 handle：row:<rowId> 或 storyboard:context"),
		"toHandleId":   connectorString("分镜目标 handle：row:<rowId> 或 storyboard:context"),
		"x":            connectorNumber("横坐标，省略时自动落位"),
		"y":            connectorNumber("纵坐标，省略时自动落位"),
	}
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             []string{"type", "id"},
		"additionalProperties": false,
	}
}

func connectorMediaArgs() map[string]any {
	return map[string]any{
		"mode":                  connectorEnum("生成模式", "image", "video", "audio", "text"),
		"prompt":                connectorString("完整提示词；媒体按 referenceNodeIds 分别编号为 @图片1 / @视频1 / @音频1"),
		"referenceNodeIds":      connectorStringArray("参考媒体节点 ID"),
		"sourceNodeId":          connectorString("文本设定来源节点 ID"),
		"logicalModelId":        connectorString("取自 model_list 的 selection.logicalModelId"),
		"channelId":             connectorString("取自 model_list 的 selection.channelId"),
		"channelModelKey":       connectorString("取自 model_list 的 selection.channelModelKey"),
		"durationSeconds":       connectorNumber("视频或音频时长（秒）"),
		"size":                  connectorString("画幅，如 3:4、16:9"),
		"quality":               connectorString("按 model_list 返回的档位取值"),
		"imageResolution":       connectorString("图片分辨率档位，未启用时省略"),
		"videoGenerateAudio":    connectorBoolean("是否生成音频，仅视频可用"),
		"videoStartFrameNodeId": connectorString("视频首帧图片节点 ID，必须同时在 referenceNodeIds 中"),
		"audioMode":             connectorEnum("音频模式，省略自动判定", "tts", "unified_edit"),
		"configurationChange":   connectorString("仅在用户明确要求改规格时使用"),
		"count":                 connectorNumber("同一次提交的数量"),
	}
}

func connectorToolSpecs() map[string]connectorToolSpec {
	specs := []connectorToolSpec{
		{
			Name:        "list_canvases",
			Description: "列出当前账号的画布，按最近更新排序。返回 id、title、updatedAt。不确定用哪张画布时先调用它，不要猜 canvasId。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindList,
			Schema: connectorSchema(map[string]any{
				"page":     connectorNumber("页码，默认 1"),
				"pageSize": connectorNumber("每页数量，默认 20，最大 100"),
				"q":        connectorString("按标题搜索"),
			}),
		},
		{
			Name:        "create_canvas",
			Description: "新建一张空白画布，返回 canvasId。标题 2~60 字。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCreate,
			Schema: connectorSchema(map[string]any{
				"title": connectorString("画布标题，2~60 字"),
			}, "title"),
		},
		{
			Name:        "canvas_get_state",
			Description: "读取画布快照，返回 snapshotHash、节点与连线。所有写操作都要带上这里返回的 snapshotHash。默认每页最多 40 个节点；hasMore 时用 nextOffset 续读，不要用页码。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasState,
			CanvasTool:  "canvas_get_state",
			Schema: connectorSchema(map[string]any{
				"canvasId":         connectorCanvasIDProperty(),
				"offset":           connectorNumber("节点分页起点，默认 0"),
				"connectionOffset": connectorNumber("连线分页起点"),
				"nodeIds":          connectorStringArray("精读最多 8 个节点，与 focusNodeIds 互斥"),
				"focusNodeIds":     connectorStringArray("连同邻居一起读，配 depth 使用"),
				"depth":            connectorNumber("从 focusNodeIds 沿连线展开的层数，0~3，默认 1"),
				"includeRelated":   connectorBoolean("读取 focusNodeIds 所在连通子图，最多 256 个节点"),
			}, "canvasId"),
		},
		{
			Name:        "canvas_list_node_types",
			Description: "列出可创建的节点类型、默认尺寸与连接约束。选 nodeType 之前必须先读它，不要凭印象猜类型名。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_list_node_types",
			Schema:      connectorSchema(map[string]any{"canvasId": connectorCanvasIDProperty()}, "canvasId"),
		},
		{
			Name:        "canvas_read_storyboard",
			Description: "分页读取分镜脚本的结构化镜头行，返回真实 rowId 与本节点 snapshotHash。改镜头前必须先用它取最新版本。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_read_storyboard",
			Schema: connectorSchema(map[string]any{
				"canvasId": connectorCanvasIDProperty(),
				"nodeId":   connectorString("真实分镜脚本节点 ID"),
				"offset":   connectorNumber("镜头行分页起点"),
			}, "canvasId", "nodeId"),
		},
		{
			Name:        "canvas_read_batch_table",
			Description: "读取批量创作表：行、参考列、mentionToken 与 snapshotHash。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_read_batch_table",
			Schema: connectorSchema(map[string]any{
				"canvasId": connectorCanvasIDProperty(),
				"nodeId":   connectorString("真实批量创作表节点 ID"),
				"offset":   connectorNumber("行分页起点"),
			}, "canvasId", "nodeId"),
		},
		{
			Name:        "canvas_apply_ops",
			Description: "创建节点、挂载账号素材、改提示词、连线，或撤销自己刚建的空节点。不提交生成、不产生费用；提交生成用 generate_media。每次最多 20 项，每项都要 type 和 id。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_apply_ops",
			Schema: connectorSchema(map[string]any{
				"canvasId":     connectorCanvasIDProperty(),
				"snapshotHash": connectorSnapshotProperty("最近一次 canvas_get_state 返回的 snapshotHash"),
				"ops": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    connectorCanvasOpSchema(),
				},
			}, "canvasId", "snapshotHash", "ops"),
		},
		{
			Name:        "canvas_create_storyboard",
			Description: "创建带真实镜头行的结构化分镜脚本节点。必须提交结构化 rows，不能用普通正文或 Markdown 伪装分镜。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_create_storyboard",
			Schema: connectorSchema(map[string]any{
				"canvasId":     connectorCanvasIDProperty(),
				"snapshotHash": connectorSnapshotProperty("最近一次 canvas_get_state 返回的 snapshotHash"),
				"nodeId":       connectorString("新的稳定分镜节点 ID"),
				"title":        connectorString("分镜脚本标题"),
				"rows":         map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "结构化镜头行"},
				"x":            connectorNumber("横坐标"),
				"y":            connectorNumber("纵坐标"),
			}, "canvasId", "snapshotHash", "nodeId", "title", "rows"),
		},
		{
			Name:        "canvas_edit_storyboard",
			Description: "追加、修改或删除分镜脚本里的单个镜头行。必须先 canvas_read_storyboard 拿最新 snapshotHash 与真实 rowId。patch 只允许镜头文本与时长。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_edit_storyboard",
			Schema: connectorSchema(map[string]any{
				"canvasId":     connectorCanvasIDProperty(),
				"snapshotHash": connectorSnapshotProperty("canvas_read_storyboard 返回的本节点 snapshotHash"),
				"nodeId":       connectorString("真实分镜脚本节点 ID"),
				"action":       connectorEnum("操作类型", "append", "update", "remove"),
				"rowId":        connectorString("update/remove 必填，append 留空"),
				"patch":        map[string]any{"type": "object", "description": "只允许镜头文本与时长"},
			}, "canvasId", "snapshotHash", "nodeId", "action"),
		},
		{
			Name:        "canvas_edit_batch_table",
			Description: "操作批量创作表：增改删行、切换 try_on/creative、设 1/5/10 并发、增删参考图列或设全局提示词。先读 canvas_read_batch_table 拿最新 snapshotHash 与 rowId。只改计划，不提交收费生成。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_edit_batch_table",
			Schema: connectorSchema(map[string]any{
				"canvasId":     connectorCanvasIDProperty(),
				"snapshotHash": connectorSnapshotProperty("canvas_read_batch_table 返回的本节点 snapshotHash"),
				"nodeId":       connectorString("真实批量创作表节点 ID"),
				"action":       connectorEnum("操作类型", "append", "update", "remove", "set_operation", "set_concurrency", "add_reference_column", "remove_reference_column", "set_global_prompt"),
				"rowId":        connectorString("update/remove 必填"),
				"patch":        map[string]any{"type": "object", "description": "仅允许 enabled、inputNodeIds、prompt"},
				"operation":    connectorEnum("创作模式", "try_on", "creative"),
				"concurrency":  connectorEnum("并发数", "1", "5", "10"),
				"globalPrompt": connectorString("非空时覆盖各行提示词，空串清除"),
			}, "canvasId", "snapshotHash", "nodeId", "action"),
		},
		{
			Name:        "canvas_arrange_nodes",
			Description: "整理节点位置：只改坐标，不改内容、不建连线。省略 nodeIds 时整理全部可整理节点，最多 50 个。单节点挪位置用 update_node 的 x/y。",
			Scope:       oauthserver.ScopeWrite,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_arrange_nodes",
			Schema: connectorSchema(map[string]any{
				"canvasId":     connectorCanvasIDProperty(),
				"snapshotHash": connectorSnapshotProperty("最近一次 canvas_get_state 返回的 snapshotHash"),
				"nodeIds":      connectorStringArray("要整理的节点，省略表示全部，最多 50 个"),
				"mode":         connectorEnum("排版模式", "auto", "flow", "byType", "row", "column", "grid"),
				"groups":       map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "横向分带分组"},
				"align":        connectorEnum("对齐方式", "left", "centerX", "right", "top", "centerY", "bottom", "distributeX", "distributeY"),
				"gap":          connectorNumber("分带间距（像素）"),
				"dryRun":       connectorBoolean("true 只预演不写入"),
			}, "canvasId", "snapshotHash"),
		},
		{
			Name:        "canvas_inspect_image",
			Description: "查看一组画布图片的画面内容。nodeIds 传真实图片节点 ID，purpose 说明要核实的问题。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_inspect_image",
			Schema: connectorSchema(map[string]any{
				"canvasId": connectorCanvasIDProperty(),
				"nodeIds":  connectorStringArray("真实图片节点 ID"),
				"purpose":  connectorString("要观察或核实的问题，不超过 500 字"),
			}, "canvasId", "nodeIds", "purpose"),
		},
		{
			Name:        "canvas_inspect_media",
			Description: "读取图片、视频或音频节点的素材事实：是否就绪、时长、分辨率、字节、格式。不带画面；要看画面用 canvas_inspect_image。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "canvas_inspect_media",
			Schema: connectorSchema(map[string]any{
				"canvasId": connectorCanvasIDProperty(),
				"nodeId":   connectorString("真实媒体节点 ID"),
				"nodeIds":  connectorStringArray("多个媒体节点 ID"),
			}, "canvasId"),
		},
		{
			Name:        "model_list",
			Description: "按 mode 与参考节点筛选当前可用模型、能力与价格。返回的 selection 要原样使用，不要自己拼模型 ID。空列表表示当前条件下不能生成。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "model_list",
			Schema: connectorSchema(map[string]any{
				"canvasId":         connectorCanvasIDProperty(),
				"mode":             connectorEnum("生成模式", "image", "video", "audio", "text"),
				"referenceNodeIds": connectorStringArray("本次要引用的媒体节点 ID，影响可用模型"),
			}, "canvasId", "mode"),
		},
		{
			Name:        "task_get",
			Description: "查询当前画布内属于当前账号的生成任务状态。返回 queued/running/succeeded/failed/cancelled 与结果。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "task_get",
			Schema: connectorSchema(map[string]any{
				"canvasId": connectorCanvasIDProperty(),
				"taskId":   connectorString("真实任务 ID"),
			}, "canvasId", "taskId"),
		},
		{
			Name:        "quote_media",
			Description: "按 generate_media 的参数只做报价，不创建任务、不扣费。用户确认积分后再提交生成。",
			Scope:       oauthserver.ScopeRead,
			ReadOnly:    true,
			Kind:        connectorKindQuote,
			Schema:      connectorSchema(connectorQuoteProperties(), "canvasId", "mode", "prompt"),
		},
		{
			Name:        "generate_media",
			Description: "提交媒体生成任务，返回 taskId 与 nodeId。会创建计费任务：先 quote_media 让用户确认。提交成功只代表已入队，必须继续 task_get 轮询到终态；失败不要自动重提或换模型。",
			Scope:       oauthserver.ScopeGenerate,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "generate_media",
			Schema:      connectorSchema(connectorMediaArgs(), "canvasId", "mode", "prompt"),
		},
		{
			Name:        "image_layer_split",
			Description: "把图片按指定对象拆成独立透明图层。参数同图片生成，mode 固定 image；先建草稿，用户确认后才提交。",
			Scope:       oauthserver.ScopeGenerate,
			Kind:        connectorKindCanvasTool,
			CanvasTool:  "image_layer_split",
			Schema:      connectorSchema(connectorMediaArgs(), "canvasId", "prompt"),
		},
	}
	index := make(map[string]connectorToolSpec, len(specs))
	for _, spec := range specs {
		index[spec.Name] = spec
	}
	return index
}

func connectorQuoteProperties() map[string]any {
	properties := connectorMediaArgs()
	properties["canvasId"] = connectorCanvasIDProperty()
	return properties
}

// ConnectorToolSummary 供诊断接口输出工具数与名称，不参与 MCP 协议。
func (s *Service) ConnectorToolSummary() []string {
	names := make([]string, 0, len(connectorToolSpecs()))
	for _, spec := range connectorToolSpecs() {
		names = append(names, fmt.Sprintf("%s(%s)", spec.Name, spec.Scope))
	}
	return names
}
