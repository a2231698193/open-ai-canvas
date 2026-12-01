// Package mcp 实现 Model Context Protocol 的 JSON-RPC 分发层。
// 只负责协议：解析请求、协商版本、列工具、把工具结果包装成 content。
// 具体工具做什么由 Caller 决定，这里不依赖任何业务类型。
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// ProtocolVersion 是服务端首选版本；客户端请求的版本在支持列表内时按客户端回声。
const ProtocolVersion = "2025-06-18"

var supportedVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC 错误码，取规范值，不要自造。
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Tool 是暴露给客户端的工具定义。Scope 用于鉴权，ReadOnly 只用于说明，不参与协议。
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Scope       string
	ReadOnly    bool
}

// ToolError 是工具执行失败时返回给模型的稳定错误码。
// 模型据此决定下一步，所以 Code 必须机器可读，Message 必须人能读懂。
type ToolError struct {
	Code    string
	Message string
}

func (e *ToolError) Error() string { return e.Message }

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Caller 提供服务端信息与工具执行能力。
type Caller interface {
	ServerInfo() (name, version string)
	Tools() []Tool
	CallTool(ctx context.Context, name string, args json.RawMessage) (any, error)
}

type Server struct {
	caller Caller
}

func NewServer(caller Caller) *Server {
	return &Server{caller: caller}
}

// Handle 处理一条 JSON-RPC 消息。返回 nil 表示这是通知，不需要响应体。
func (s *Server) Handle(ctx context.Context, body []byte) []byte {
	var request Request
	if err := json.Unmarshal(body, &request); err != nil {
		return encode(Response{JSONRPC: "2.0", Error: &rpcError{Code: CodeParseError, Message: "请求不是合法 JSON"}})
	}
	if request.JSONRPC != "" && request.JSONRPC != "2.0" {
		return encode(errorResponse(request.ID, CodeInvalidRequest, "只支持 JSON-RPC 2.0"))
	}
	if strings.TrimSpace(request.Method) == "" {
		return encode(errorResponse(request.ID, CodeInvalidRequest, "缺少 method"))
	}
	// 通知没有 id，按规范不得返回响应。
	if len(request.ID) == 0 || string(request.ID) == "null" {
		return nil
	}

	switch request.Method {
	case "initialize":
		return encode(Response{JSONRPC: "2.0", ID: request.ID, Result: s.initializeResult(request.Params)})
	case "ping":
		return encode(Response{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{}})
	case "tools/list":
		return encode(Response{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{"tools": s.toolList()}})
	case "tools/call":
		return encode(s.callTool(ctx, request))
	default:
		return encode(errorResponse(request.ID, CodeMethodNotFound, "不支持的方法："+request.Method))
	}
}

func (s *Server) initializeResult(params json.RawMessage) map[string]any {
	version := ProtocolVersion
	var input struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(params, &input); err == nil && input.ProtocolVersion != "" {
		for _, supported := range supportedVersions {
			if supported == input.ProtocolVersion {
				version = input.ProtocolVersion
				break
			}
		}
	}
	name, serverVersion := s.caller.ServerInfo()
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": name, "version": serverVersion},
	}
}

func (s *Server) toolList() []map[string]any {
	tools := s.caller.Tools()
	list := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		schema := tool.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		entry := map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
			"inputSchema": schema,
		}
		if tool.ReadOnly {
			entry["annotations"] = map[string]any{"readOnlyHint": true}
		}
		list = append(list, entry)
	}
	return list
}

func (s *Server) callTool(ctx context.Context, request Request) Response {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return errorResponse(request.ID, CodeInvalidParams, "tools/call 缺少 name")
	}
	args := params.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	result, err := s.caller.CallTool(ctx, params.Name, args)
	if err != nil {
		// 只有显式声明的 ToolError 才把文案交给模型；未分类错误一律遮蔽，
		// 否则仓储、上游响应体这类内容会直接进入对话。
		code := "TOOL_FAILED"
		message := "工具执行失败，请稍后重试"
		var toolErr *ToolError
		if errors.As(err, &toolErr) {
			code = toolErr.Code
			message = toolErr.Message
		}
		return Response{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": code + ": " + message}},
			"isError": true,
		}}
	}
	return Response{JSONRPC: "2.0", ID: request.ID, Result: map[string]any{
		"content": []map[string]any{{"type": "text", "text": encodeText(result)}},
		"isError": false,
	}}
}

func errorResponse(id json.RawMessage, code int, message string) Response {
	return Response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}}
}

func encode(value Response) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"响应编码失败"}}`)
	}
	return body
}

// encodeText 把工具结果序列化成模型可读的 JSON；不可序列化时退化为字符串。
func encodeText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "工具已执行，但结果无法序列化"
	}
	return string(body)
}
