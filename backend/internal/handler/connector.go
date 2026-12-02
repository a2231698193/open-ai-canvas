// WorkBuddy 连接器的 HTTP 面：OAuth 授权服务端 + MCP 端点。
//
// 授权码与令牌都不经过浏览器存储：授权码走重定向，令牌由 WorkBuddy 云端托管，
// 端侧只持有 Bearer token。这里只做协议投影，业务判断在 app 层。
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"yingce/backend/internal/mcp"
	"yingce/backend/internal/oauthserver"
	"yingce/backend/internal/service"

	"github.com/gin-gonic/gin"
)

// RegisterConnectorRoutes 挂载连接器路由。well-known 与 oauth 必须在根路径，
// MCP 端点跟业务 API 一样在 /api 下。
func RegisterConnectorRoutes(root gin.IRoutes, api *gin.RouterGroup, svc *service.Service) {
	root.GET("/.well-known/oauth-protected-resource", connectorProtectedResourceHandler())
	root.GET("/.well-known/oauth-protected-resource/api/mcp", connectorProtectedResourceHandler())
	root.GET("/.well-known/oauth-authorization-server", connectorAuthorizationServerHandler())
	root.POST("/oauth/register", connectorRegisterHandler(svc))
	root.GET("/oauth/authorize", connectorAuthorizePageHandler(svc))
	root.POST("/oauth/authorize", connectorAuthorizeDecisionHandler(svc))
	root.POST("/oauth/token", connectorTokenHandler(svc))
	api.POST("/mcp", connectorMCPHandler(svc))
	api.GET("/mcp", connectorMCPGetHandler())
}

func connectorBaseURL(c *gin.Context) string {
	if raw := strings.TrimRight(strings.TrimSpace(os.Getenv("CANVAS_PUBLIC_BASE_URL")), "/"); raw != "" {
		return raw
	}
	scheme := "http"
	if c.Request.TLS != nil || strings.EqualFold(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")), "https") {
		scheme = "https"
	}
	return scheme + "://" + c.Request.Host
}

func connectorMCPURL(base string) string {
	return base + "/api/mcp"
}

func connectorProtectedResourceHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		base := connectorBaseURL(c)
		c.Header("Cache-Control", "public, max-age=300")
		c.JSON(http.StatusOK, oauthserver.ProtectedResourceMetadata{
			Resource:               connectorMCPURL(base),
			AuthorizationServers:   []string{base},
			ScopesSupported:        oauthserver.Scopes,
			BearerMethodsSupported: []string{"header"},
		})
	}
}

func connectorAuthorizationServerHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		base := connectorBaseURL(c)
		c.Header("Cache-Control", "public, max-age=300")
		c.JSON(http.StatusOK, oauthserver.AuthorizationServerMetadata{
			Issuer:                            base,
			AuthorizationEndpoint:             base + "/oauth/authorize",
			TokenEndpoint:                     base + "/oauth/token",
			RegistrationEndpoint:              base + "/oauth/register",
			ScopesSupported:                   oauthserver.Scopes,
			ResponseTypesSupported:            []string{"code"},
			GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
			CodeChallengeMethodsSupported:     []string{"S256"},
			TokenEndpointAuthMethodsSupported: []string{"none"},
		})
	}
}

// connectorRegisterHandler 实现 RFC 7591 动态客户端注册。
func connectorRegisterHandler(svc *service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 动态注册是公网匿名写入口，每条请求都会落一行客户端记录，必须限频。
		if !enforceRateLimit(c, "connector-register:"+c.ClientIP(), 30, 10*time.Minute) {
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
		var input struct {
			ClientName   string   `json:"client_name"`
			RedirectURIs []string `json:"redirect_uris"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			oauthserver.WriteError(c.Writer, http.StatusBadRequest, "invalid_client_metadata", "请求体必须是 JSON")
			return
		}
		view, err := svc.RegisterConnectorClient(input.ClientName, input.RedirectURIs)
		if err != nil {
			writeConnectorOAuthError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusCreated, view)
	}
}

// connectorAuthorizePageHandler 渲染同意页。未登录先跳画布登录，登录后回到本页。
func connectorAuthorizePageHandler(svc *service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		input := connectorAuthorizeInput(c)
		// 先校验请求本身再管登录态：客户端未注册、回调地址不在白名单、缺 PKCE 时
		// 必须当场失败，不能先跳登录页再报错（RFC 6749 要求在展示界面前完成校验）。
		target, err := svc.ReviewConnectorAuthorization(input)
		if err != nil {
			writeConnectorOAuthError(c, err)
			return
		}
		if _, err := currentUser(c, svc); err != nil {
			next := c.Request.URL.RequestURI()
			c.Redirect(http.StatusFound, "/login?next="+url.QueryEscape(next))
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := connectorConsentTemplate.Execute(c.Writer, target); err != nil {
			c.Status(http.StatusInternalServerError)
		}
	}
}

// connectorAuthorizeDecisionHandler 处理用户同意或拒绝。授权码只在这里签发一次。
func connectorAuthorizeDecisionHandler(svc *service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		input := connectorAuthorizeInput(c)
		target, err := svc.ReviewConnectorAuthorization(input)
		if err != nil {
			writeConnectorOAuthError(c, err)
			return
		}
		user, err := currentUser(c, svc)
		if err != nil {
			next := c.Request.URL.RequestURI()
			c.Redirect(http.StatusFound, "/login?next="+url.QueryEscape(next))
			return
		}
		if strings.TrimSpace(c.PostForm("decision")) != "approve" {
			// 拒绝也要按协议回到 redirect_uri，否则客户端只能干等超时。
			c.Redirect(http.StatusFound, connectorAuthorizeRedirect(target.RedirectURI, map[string]string{
				"error": "access_denied",
				"state": target.State,
			}))
			return
		}
		_, code, err := svc.GrantConnectorAuthorization(user.ID, input)
		if err != nil {
			writeConnectorOAuthError(c, err)
			return
		}
		c.Redirect(http.StatusFound, connectorAuthorizeRedirect(target.RedirectURI, map[string]string{
			"code":  code,
			"state": target.State,
		}))
	}
}

func connectorAuthorizeInput(c *gin.Context) service.ConnectorAuthorizeRequest {
	value := func(key string) string {
		if raw := c.PostForm(key); raw != "" {
			return raw
		}
		return c.Query(key)
	}
	return service.ConnectorAuthorizeRequest{
		ClientID:            value("client_id"),
		RedirectURI:         value("redirect_uri"),
		ResponseType:        value("response_type"),
		Scope:               value("scope"),
		State:               value("state"),
		CodeChallenge:       value("code_challenge"),
		CodeChallengeMethod: value("code_challenge_method"),
	}
}

func connectorAuthorizeRedirect(redirectURI string, params map[string]string) string {
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	query := parsed.Query()
	for key, value := range params {
		if value == "" {
			continue
		}
		query.Set(key, value)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func connectorTokenHandler(svc *service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !enforceRateLimit(c, "connector-token:"+c.ClientIP(), 120, time.Minute) {
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
		input := service.ConnectorTokenRequest{
			GrantType:    c.PostForm("grant_type"),
			Code:         c.PostForm("code"),
			RedirectURI:  c.PostForm("redirect_uri"),
			ClientID:     c.PostForm("client_id"),
			CodeVerifier: c.PostForm("code_verifier"),
			RefreshToken: c.PostForm("refresh_token"),
		}
		// 兼容 JSON 提交：部分客户端不按表单编码发换票请求。
		if strings.HasPrefix(c.GetHeader("Content-Type"), "application/json") {
			var body struct {
				GrantType    string `json:"grant_type"`
				Code         string `json:"code"`
				RedirectURI  string `json:"redirect_uri"`
				ClientID     string `json:"client_id"`
				CodeVerifier string `json:"code_verifier"`
				RefreshToken string `json:"refresh_token"`
			}
			if err := c.ShouldBindJSON(&body); err != nil {
				oauthserver.WriteError(c.Writer, http.StatusBadRequest, "invalid_request", "请求体必须是 JSON")
				return
			}
			input = service.ConnectorTokenRequest{
				GrantType:    body.GrantType,
				Code:         body.Code,
				RedirectURI:  body.RedirectURI,
				ClientID:     body.ClientID,
				CodeVerifier: body.CodeVerifier,
				RefreshToken: body.RefreshToken,
			}
		}
		result, err := svc.ExchangeConnectorToken(input)
		if err != nil {
			writeConnectorOAuthError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"access_token":  result.AccessToken,
			"token_type":    result.TokenType,
			"expires_in":    result.ExpiresIn,
			"refresh_token": result.RefreshToken,
			"scope":         result.Scope,
		})
	}
}

// connectorMCPGetHandler 明确拒绝 SSE 长连接：本服务端只支持请求-响应式 streamableHttp。
func connectorMCPGetHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Allow", "POST")
		c.Status(http.StatusMethodNotAllowed)
	}
}

func connectorMCPHandler(svc *service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		base := connectorBaseURL(c)
		user, scopes, err := svc.ConnectorUserForToken(connectorBearerToken(c))
		if err != nil {
			c.Header("WWW-Authenticate", oauthserver.BearerChallenge(base+"/.well-known/oauth-protected-resource"))
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_token", "error_description": "访问令牌无效或已过期"})
			return
		}
		if !enforceRateLimit(c, "connector-mcp:"+user.ID, 300, time.Minute) {
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
			return
		}
		caller := connectorMCPCaller{svc: svc, userID: user.ID, scopes: scopes}
		response := mcp.NewServer(caller).Handle(c.Request.Context(), body)
		if response == nil {
			c.Status(http.StatusAccepted)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "application/json; charset=utf-8", response)
	}
}

func connectorBearerToken(c *gin.Context) string {
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(header) < 7 || !strings.EqualFold(header[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

type connectorMCPCaller struct {
	svc    *service.Service
	userID string
	scopes string
}

func (a connectorMCPCaller) ServerInfo() (string, string) {
	return a.svc.ConnectorServerInfo()
}

func (a connectorMCPCaller) Tools() []mcp.Tool {
	return a.svc.ConnectorTools()
}

func (a connectorMCPCaller) CallTool(ctx context.Context, name string, args json.RawMessage) (any, error) {
	return a.svc.CallConnectorTool(ctx, a.userID, a.scopes, name, args)
}

// writeConnectorOAuthError 把协议错误投影成 RFC 6749 的 error 响应。
func writeConnectorOAuthError(c *gin.Context, err error) {
	var oauthErr *oauthserver.Error
	if errors.As(err, &oauthErr) {
		status := http.StatusBadRequest
		if oauthErr.Code == "invalid_client" {
			status = http.StatusUnauthorized
		}
		oauthserver.WriteError(c.Writer, status, oauthErr.Code, oauthErr.Description)
		return
	}
	oauthserver.WriteError(c.Writer, http.StatusInternalServerError, "server_error", "授权服务暂时不可用")
}

func connectorScopeLabel(scope string) string {
	switch scope {
	case oauthserver.ScopeRead:
		return "读取你的画布、分镜、批量表与任务状态"
	case oauthserver.ScopeWrite:
		return "在你的画布上增改节点、连线、分镜与批量表"
	case oauthserver.ScopeGenerate:
		return "提交图片、视频、音频生成任务（会消耗积分）"
	default:
		return scope
	}
}

var connectorConsentTemplate = template.Must(template.New("connector-consent").Funcs(template.FuncMap{
	"scopeLabel": connectorScopeLabel,
}).Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>授权 {{.ClientName}} 访问灵感画布</title>
<style>
:root { color-scheme: light dark; }
* { box-sizing: border-box; }
body { margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif;
  background: #f5f5f7; color: #1d1d1f; padding: 24px; }
.card { width: 100%; max-width: 440px; background: #fff; border-radius: 16px; padding: 32px;
  box-shadow: 0 1px 2px rgba(0,0,0,.04), 0 12px 32px rgba(0,0,0,.06); }
.brand { display: flex; align-items: center; gap: 10px; margin-bottom: 24px; font-size: 13px; color: #6e6e73; }
.dot { width: 10px; height: 10px; border-radius: 3px; background: linear-gradient(135deg,#7C5CFF,#5A3AE8); }
h1 { font-size: 20px; font-weight: 600; margin: 0 0 8px; }
p.lead { font-size: 14px; line-height: 1.6; color: #6e6e73; margin: 0 0 20px; }
ul { list-style: none; padding: 0; margin: 0 0 24px; }
li { font-size: 14px; line-height: 1.6; padding: 12px 14px; background: #f5f5f7; border-radius: 10px; margin-bottom: 8px; }
.actions { display: flex; gap: 12px; }
button { flex: 1; font: inherit; font-size: 14px; font-weight: 500; padding: 11px 16px; border-radius: 10px;
  border: 1px solid transparent; cursor: pointer; }
button.primary { background: #5A3AE8; color: #fff; }
button.primary:hover { background: #4a2fd0; }
button.ghost { background: transparent; color: #6e6e73; border-color: #d2d2d7; }
button.ghost:hover { color: #1d1d1f; }
.note { font-size: 12px; color: #86868b; margin-top: 18px; line-height: 1.6; }
@media (prefers-color-scheme: dark) {
  body { background: #0f0f10; color: #f5f5f7; }
  .card { background: #1c1c1e; box-shadow: none; border: 1px solid #2c2c2e; }
  .brand, p.lead, .note { color: #98989d; }
  li { background: #2c2c2e; }
  button.ghost { color: #98989d; border-color: #3a3a3c; }
  button.ghost:hover { color: #f5f5f7; }
}
</style>
</head>
<body>
<form class="card" method="post" action="/oauth/authorize">
  <div class="brand"><span class="dot"></span>灵感画布</div>
  <h1>授权 {{.ClientName}}</h1>
  <p class="lead">{{.ClientName}} 申请访问你的灵感画布账号。授权后它可以在你授权的范围内代你操作画布。</p>
  <ul>
    {{range .Scopes}}<li>{{scopeLabel .}}</li>{{end}}
  </ul>
  <input type="hidden" name="client_id" value="{{.ClientID}}">
  <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
  <input type="hidden" name="response_type" value="code">
  <input type="hidden" name="scope" value="{{.Scope}}">
  <input type="hidden" name="state" value="{{.State}}">
  <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
  <input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}">
  <div class="actions">
    <button type="submit" name="decision" value="deny" class="ghost">取消</button>
    <button type="submit" name="decision" value="approve" class="primary">同意授权</button>
  </div>
  <p class="note">令牌由 WorkBuddy 云端托管，灵感不会把你的账号密码交给第三方。可随时在 WorkBuddy 的连接器设置里断开。</p>
</form>
</body>
</html>`))
