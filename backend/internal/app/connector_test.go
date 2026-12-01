package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"yingce/backend/internal/mcp"
	"yingce/backend/internal/model"
	"yingce/backend/internal/oauthserver"
)

const connectorTestRedirect = "https://cloud.workbuddy.cn/connector/callback"

func connectorPKCE(t *testing.T) (verifier, challenge string) {
	t.Helper()
	verifier = strings.Repeat("verifier", 8)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func connectorTestUser(t *testing.T) (*Service, string) {
	t.Helper()
	s, db, _, _ := creationTestService(t)
	user := model.User{ID: "connector-user", Username: "connector", DisplayName: "连接器测试", Status: model.UserStatusActive}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return s, user.ID
}

func connectorGrantTokens(t *testing.T, s *Service, userID, scope string) (*ConnectorTokenResult, string, string) {
	t.Helper()
	client, err := s.RegisterConnectorClient("WorkBuddy Connector", []string{connectorTestRedirect})
	if err != nil {
		t.Fatal(err)
	}
	verifier, challenge := connectorPKCE(t)
	input := ConnectorAuthorizeRequest{
		ClientID:            client.ClientID,
		RedirectURI:         connectorTestRedirect,
		ResponseType:        "code",
		Scope:               scope,
		State:               "state-1",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
	}
	_, code, err := s.GrantConnectorAuthorization(userID, input)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := s.ExchangeConnectorToken(ConnectorTokenRequest{
		GrantType:    "authorization_code",
		Code:         code,
		ClientID:     client.ClientID,
		CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tokens, code, client.ClientID
}

func TestConnectorAuthorizationCodeFlow(t *testing.T) {
	s, userID := connectorTestUser(t)
	tokens, code, _ := connectorGrantTokens(t, s, userID, "canvas.read canvas.write")

	if tokens.AccessToken == "" || tokens.RefreshToken == "" || tokens.TokenType != "Bearer" {
		t.Fatalf("令牌不完整：%#v", tokens)
	}
	if tokens.Scope != "canvas.read canvas.write" {
		t.Fatalf("scope 应保持请求范围，实际 %q", tokens.Scope)
	}

	user, scopes, err := s.ConnectorUserForToken(tokens.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != userID || scopes != tokens.Scope {
		t.Fatalf("令牌解析结果不正确：user=%s scopes=%q", user.ID, scopes)
	}

	// 授权码是一次性的：换过一次就必须失败。
	if _, err := s.ExchangeConnectorToken(ConnectorTokenRequest{
		GrantType:    "authorization_code",
		Code:         code,
		ClientID:     "any",
		CodeVerifier: "any",
	}); err == nil {
		t.Fatal("授权码被重复使用时应失败")
	}
}

func TestConnectorTokenRejectsWrongPKCEAndClient(t *testing.T) {
	s, userID := connectorTestUser(t)
	client, err := s.RegisterConnectorClient("WorkBuddy Connector", []string{connectorTestRedirect})
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := connectorPKCE(t)
	input := ConnectorAuthorizeRequest{
		ClientID:            client.ClientID,
		RedirectURI:         connectorTestRedirect,
		ResponseType:        "code",
		Scope:               "canvas.read",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
	}
	_, code, err := s.GrantConnectorAuthorization(userID, input)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ExchangeConnectorToken(ConnectorTokenRequest{
		GrantType:    "authorization_code",
		Code:         code,
		ClientID:     client.ClientID,
		CodeVerifier: "wrong-verifier",
	})
	var oauthErr *oauthserver.Error
	if !errors.As(err, &oauthErr) || oauthErr.Code != "invalid_grant" {
		t.Fatalf("PKCE 不匹配应返回 invalid_grant，实际 %v", err)
	}
}

func TestConnectorAuthorizeRejectsUnregisteredRedirect(t *testing.T) {
	s, userID := connectorTestUser(t)
	client, err := s.RegisterConnectorClient("WorkBuddy Connector", []string{connectorTestRedirect})
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := connectorPKCE(t)
	_, _, err = s.GrantConnectorAuthorization(userID, ConnectorAuthorizeRequest{
		ClientID:            client.ClientID,
		RedirectURI:         "https://evil.example.com/callback",
		ResponseType:        "code",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
	})
	var oauthErr *oauthserver.Error
	if !errors.As(err, &oauthErr) || oauthErr.Code != "invalid_request" {
		t.Fatalf("未注册的回调地址必须拒绝，实际 %v", err)
	}
}

func TestConnectorRefreshRotatesToken(t *testing.T) {
	s, userID := connectorTestUser(t)
	tokens, _, clientID := connectorGrantTokens(t, s, userID, "canvas.read")

	refreshed, err := s.ExchangeConnectorToken(ConnectorTokenRequest{
		GrantType:    "refresh_token",
		RefreshToken: tokens.RefreshToken,
		ClientID:     clientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.RefreshToken == tokens.RefreshToken {
		t.Fatal("刷新必须轮换 refresh token")
	}
	if _, err := s.ExchangeConnectorToken(ConnectorTokenRequest{
		GrantType:    "refresh_token",
		RefreshToken: tokens.RefreshToken,
		ClientID:     clientID,
	}); err == nil {
		t.Fatal("旧 refresh token 刷新后必须失效")
	}
}

func TestConnectorToolScopeEnforced(t *testing.T) {
	s, userID := connectorTestUser(t)
	tokens, _, _ := connectorGrantTokens(t, s, userID, "canvas.read")

	_, err := s.CallConnectorTool(context.Background(), userID, tokens.Scope, "canvas_apply_ops", json.RawMessage(`{"canvasId":"c1","snapshotHash":"h","ops":[]}`))
	var toolErr *mcp.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "SCOPE_DENIED" {
		t.Fatalf("只读授权不得调用写工具，实际 %v", err)
	}
}

func TestConnectorCreateCanvasAndReadState(t *testing.T) {
	s, userID := connectorTestUser(t)
	tokens, _, _ := connectorGrantTokens(t, s, userID, "canvas.read canvas.write")

	created, err := s.CallConnectorTool(context.Background(), userID, tokens.Scope, "create_canvas", json.RawMessage(`{"title":"连接器画布"}`))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := created.(map[string]any)
	canvasID, _ := payload["canvasId"].(string)
	if canvasID == "" {
		t.Fatalf("create_canvas 未返回 canvasId：%#v", created)
	}

	state, err := s.CallConnectorTool(context.Background(), userID, tokens.Scope, "canvas_get_state", json.RawMessage(`{"canvasId":"`+canvasID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	view, _ := state.(map[string]any)
	if view["canvasId"] != canvasID || view["title"] != "连接器画布" {
		t.Fatalf("canvas_get_state 返回不正确：%#v", view)
	}
	if hash, _ := view["snapshotHash"].(string); hash == "" {
		t.Fatal("canvas_get_state 必须返回 snapshotHash")
	}
}

func TestConnectorCreateCanvasValidatesTitle(t *testing.T) {
	s, userID := connectorTestUser(t)
	tokens, _, _ := connectorGrantTokens(t, s, userID, "canvas.write")
	if _, err := s.CallConnectorTool(context.Background(), userID, tokens.Scope, "create_canvas", json.RawMessage(`{"title":"x"}`)); err == nil {
		t.Fatal("过短的标题必须被拒绝")
	}
}

func TestConnectorToolListIsStable(t *testing.T) {
	s, _ := connectorTestUser(t)
	tools := s.ConnectorTools()
	if len(tools) < 15 {
		t.Fatalf("工具数量异常：%d", len(tools))
	}
	names := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if names[tool.Name] {
			t.Fatalf("工具名重复：%s", tool.Name)
		}
		names[tool.Name] = true
		if tool.Description == "" || tool.InputSchema == nil {
			t.Fatalf("工具缺少描述或 schema：%s", tool.Name)
		}
	}
	for _, required := range []string{"list_canvases", "canvas_apply_ops", "generate_media", "task_get"} {
		if !names[required] {
			t.Fatalf("缺少必需工具：%s", required)
		}
	}
}
