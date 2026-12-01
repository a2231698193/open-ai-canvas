package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type stubCaller struct {
	tools []Tool
	err   error
}

func (s stubCaller) ServerInfo() (string, string) { return "test-server", "9.9.9" }

func (s stubCaller) Tools() []Tool { return s.tools }

func (s stubCaller) CallTool(ctx context.Context, name string, args json.RawMessage) (any, error) {
	if s.err != nil {
		return nil, s.err
	}
	return map[string]any{"echo": name, "args": string(args)}, nil
}

func decodeResponse(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var response map[string]any
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("响应不是合法 JSON：%v (%s)", err, body)
	}
	return response
}

func TestInitializeEchoesSupportedVersion(t *testing.T) {
	server := NewServer(stubCaller{})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	response := decodeResponse(t, body)
	result, _ := response["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("应回声客户端版本，实际 %#v", result)
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "test-server" {
		t.Fatalf("serverInfo 不正确：%#v", info)
	}
}

func TestInitializeFallsBackToLatestForUnknownVersion(t *testing.T) {
	server := NewServer(stubCaller{})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`))
	result, _ := decodeResponse(t, body)["result"].(map[string]any)
	if result["protocolVersion"] != ProtocolVersion {
		t.Fatalf("未知版本应回落到最新，实际 %#v", result["protocolVersion"])
	}
}

func TestNotificationHasNoResponse(t *testing.T) {
	server := NewServer(stubCaller{})
	if body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); body != nil {
		t.Fatalf("通知不应有响应体，实际 %s", body)
	}
}

func TestToolsListShape(t *testing.T) {
	server := NewServer(stubCaller{tools: []Tool{{Name: "demo", Description: "演示", InputSchema: map[string]any{"type": "object"}, ReadOnly: true}}})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	result, _ := decodeResponse(t, body)["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("工具数量不正确：%#v", result)
	}
	entry, _ := tools[0].(map[string]any)
	if entry["name"] != "demo" || entry["inputSchema"] == nil {
		t.Fatalf("工具条目缺少必需字段：%#v", entry)
	}
	if entry["annotations"] == nil {
		t.Fatal("只读工具应带 readOnlyHint")
	}
}

func TestToolErrorBecomesIsErrorContent(t *testing.T) {
	server := NewServer(stubCaller{err: &ToolError{Code: "CANVAS_NOT_FOUND", Message: "画布不存在"}})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"demo","arguments":{}}}`))
	result, _ := decodeResponse(t, body)["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("工具失败应标记 isError：%#v", result)
	}
	content, _ := result["content"].([]any)
	first, _ := content[0].(map[string]any)
	if first["text"] != "CANVAS_NOT_FOUND: 画布不存在" {
		t.Fatalf("错误文案应带稳定错误码，实际 %#v", first["text"])
	}
}

func TestUnknownMethodReturnsMethodNotFound(t *testing.T) {
	server := NewServer(stubCaller{})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`))
	response := decodeResponse(t, body)
	rpcErr, _ := response["error"].(map[string]any)
	if int(rpcErr["code"].(float64)) != CodeMethodNotFound {
		t.Fatalf("未知方法应返回 -32601，实际 %#v", rpcErr)
	}
}

func TestParseErrorIsReported(t *testing.T) {
	server := NewServer(stubCaller{})
	response := decodeResponse(t, server.Handle(context.Background(), []byte(`{`)))
	rpcErr, _ := response["error"].(map[string]any)
	if int(rpcErr["code"].(float64)) != CodeParseError {
		t.Fatalf("坏 JSON 应返回 -32700，实际 %#v", rpcErr)
	}
}

func TestGenericErrorIsMasked(t *testing.T) {
	server := NewServer(stubCaller{err: errors.New("database password leaked")})
	body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"demo","arguments":{}}}`))
	result, _ := decodeResponse(t, body)["result"].(map[string]any)
	content, _ := result["content"].([]any)
	first, _ := content[0].(map[string]any)
	if first["text"] == "database password leaked" {
		t.Fatal("未分类错误不应把原始文案返回给模型")
	}
}
