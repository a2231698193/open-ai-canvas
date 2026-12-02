package handler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"yingce/backend/internal/auth"
	"yingce/backend/internal/database"
	"yingce/backend/internal/model"
	"yingce/backend/internal/repository"
	"yingce/backend/internal/service"
)

func newConnectorHTTPTest(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	t.Setenv("REDIS_URL", "")
	t.Setenv("CANVAS_PUBLIC_BASE_URL", "https://canvas.example.com")
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := database.MigrateSchema(db); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.User{ID: "connector-user", Username: "connector-http", Role: model.UserRoleUser, Status: model.UserStatusActive},
		&model.AuthSession{ID: "session", UserID: "connector-user", TokenHash: auth.HashToken("connector-token"), ExpiresAt: time.Now().Add(time.Hour)},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := service.New(repository.New(db), t.TempDir())
	t.Cleanup(func() { _ = svc.Close() })
	previousRuntime := runtimeService
	runtimeService = svc
	t.Cleanup(func() { runtimeService = previousRuntime })

	router := gin.New()
	router.Use(RequestCorrelationMiddleware())
	api := router.Group("/api")
	RegisterCanvasAPI(api, svc)
	RegisterConnectorRoutes(router, api, svc)
	return router, db
}

// 校验必须先于登录跳转：否则未注册的回调地址会把用户带去登录页，登录完才报错。
func TestConnectorAuthorizeValidatesBeforeLogin(t *testing.T) {
	router, _ := newConnectorHTTPTest(t)

	registerBody := `{"client_name":"WorkBuddy Connector","redirect_uris":["https://cloud.workbuddy.cn/connector/callback"]}`
	registerReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerOut := httptest.NewRecorder()
	router.ServeHTTP(registerOut, registerReq)
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(registerOut.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatalf("注册失败：%s", registerOut.Body.String())
	}

	cases := []struct {
		name string
		path string
	}{
		{"未注册的 client_id", "/oauth/authorize?response_type=code&client_id=bogus&redirect_uri=https%3A%2F%2Fx.com%2Fcb&code_challenge=abc&code_challenge_method=S256"},
		{"缺少 PKCE", "/oauth/authorize?response_type=code&client_id=" + client.ClientID + "&redirect_uri=https%3A%2F%2Fcloud.workbuddy.cn%2Fconnector%2Fcallback"},
		{"未注册的回调地址", "/oauth/authorize?response_type=code&client_id=" + client.ClientID + "&redirect_uri=https%3A%2F%2Fevil.example.com%2Fcb&code_challenge=abc&code_challenge_method=S256"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			router.ServeHTTP(out, httptest.NewRequest(http.MethodGet, testCase.path, nil))
			// invalid_client 按 RFC 6749 用 401，其余协议错误用 400；共同点是都不跳登录页。
			if out.Code != http.StatusBadRequest && out.Code != http.StatusUnauthorized {
				t.Fatalf("应在登录跳转前直接拒绝，实际 %d %s", out.Code, out.Body.String())
			}
			if !strings.Contains(out.Body.String(), `"error"`) {
				t.Fatalf("应返回 OAuth 错误体，实际 %s", out.Body.String())
			}
		})
	}
}

func connectorTestSessionCookie() *http.Cookie {
	return &http.Cookie{Name: service.SessionCookieName, Value: "session.connector-token"}
}

// parseConsentHiddenInputs 抽出同意页里的隐藏字段，让测试提交的正是浏览器会提交的内容。
var consentHiddenInputPattern = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

func parseConsentHiddenInputs(t *testing.T, page string) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for _, match := range consentHiddenInputPattern.FindAllStringSubmatch(page, -1) {
		values[match[1]] = html.UnescapeString(match[2])
	}
	if len(values) == 0 {
		t.Fatalf("同意页没有解析到任何隐藏字段：%s", page)
	}
	return values
}

func TestConnectorOAuthAndMCPOverHTTP(t *testing.T) {
	router, _ := newConnectorHTTPTest(t)

	// 1. 动态注册
	registerBody := `{"client_name":"WorkBuddy Connector","redirect_uris":["https://cloud.workbuddy.cn/connector/callback"]}`
	registerReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(registerBody))
	registerReq.Header.Set("Content-Type", "application/json")
	registerOut := httptest.NewRecorder()
	router.ServeHTTP(registerOut, registerReq)
	if registerOut.Code != http.StatusCreated {
		t.Fatalf("注册失败：%d %s", registerOut.Code, registerOut.Body.String())
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(registerOut.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatalf("注册响应缺少 client_id：%s", registerOut.Body.String())
	}

	// 2. 同意页需要登录态
	verifier := strings.Repeat("pkce-verifier", 6)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authorizePath := "/oauth/authorize?response_type=code&client_id=" + url.QueryEscape(client.ClientID) +
		"&redirect_uri=" + url.QueryEscape("https://cloud.workbuddy.cn/connector/callback") +
		"&scope=" + url.QueryEscape("canvas.read canvas.write") +
		"&state=state-1&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"

	anonymous := httptest.NewRecorder()
	router.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, authorizePath, nil))
	if anonymous.Code != http.StatusFound || !strings.Contains(anonymous.Header().Get("Location"), "/login") {
		t.Fatalf("未登录应跳登录页，实际 %d %s", anonymous.Code, anonymous.Header().Get("Location"))
	}

	pageReq := httptest.NewRequest(http.MethodGet, authorizePath, nil)
	pageReq.AddCookie(connectorTestSessionCookie())
	pageOut := httptest.NewRecorder()
	router.ServeHTTP(pageOut, pageReq)
	if pageOut.Code != http.StatusOK || !strings.Contains(pageOut.Body.String(), "授权") {
		t.Fatalf("同意页渲染失败：%d %s", pageOut.Code, pageOut.Body.String())
	}

	// 3. 同意后跳回回调地址并带授权码。表单必须完全模拟浏览器：
	// 只提交同意页真实渲染出的隐藏字段，漏字段就会像真实用户一样失败。
	form := url.Values{}
	for key, value := range parseConsentHiddenInputs(t, pageOut.Body.String()) {
		form.Set(key, value)
	}
	form.Set("decision", "approve")
	if form.Get("code_challenge") == "" {
		t.Fatalf("同意页缺少 code_challenge 隐藏字段：%s", pageOut.Body.String())
	}
	approveReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	approveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	approveReq.AddCookie(connectorTestSessionCookie())
	approveOut := httptest.NewRecorder()
	router.ServeHTTP(approveOut, approveReq)
	if approveOut.Code != http.StatusFound {
		t.Fatalf("同意后应重定向：%d %s", approveOut.Code, approveOut.Body.String())
	}
	location, err := url.Parse(approveOut.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if code == "" || location.Query().Get("state") != "state-1" {
		t.Fatalf("回调地址缺少 code 或 state：%s", location.String())
	}

	// 4. 换票
	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {client.ClientID},
		"code_verifier": {verifier},
	}
	tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenOut := httptest.NewRecorder()
	router.ServeHTTP(tokenOut, tokenReq)
	if tokenOut.Code != http.StatusOK {
		t.Fatalf("换票失败：%d %s", tokenOut.Code, tokenOut.Body.String())
	}
	var tokens struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(tokenOut.Body.Bytes(), &tokens); err != nil || tokens.AccessToken == "" {
		t.Fatalf("换票响应缺少 access_token：%s", tokenOut.Body.String())
	}

	// 5. 用 Bearer 调 MCP
	mcpCall := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}

	listOut := mcpCall(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if listOut.Code != http.StatusOK {
		t.Fatalf("tools/list 失败：%d %s", listOut.Code, listOut.Body.String())
	}
	var listResponse struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listOut.Body.Bytes(), &listResponse); err != nil {
		t.Fatal(err)
	}
	if len(listResponse.Result.Tools) < 15 {
		t.Fatalf("工具数量异常：%d", len(listResponse.Result.Tools))
	}

	createOut := mcpCall(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"create_canvas","arguments":{"title":"HTTP 画布"}}}`)
	if createOut.Code != http.StatusOK {
		t.Fatalf("create_canvas 失败：%d %s", createOut.Code, createOut.Body.String())
	}
	var callResponse struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(createOut.Body.Bytes(), &callResponse); err != nil {
		t.Fatal(err)
	}
	if callResponse.Result.IsError {
		t.Fatalf("create_canvas 返回错误：%s", callResponse.Result.Content[0].Text)
	}
	if !strings.Contains(callResponse.Result.Content[0].Text, "canvasId") {
		t.Fatalf("create_canvas 结果缺少 canvasId：%s", callResponse.Result.Content[0].Text)
	}

	// 6. 越权 scope：只读令牌不能写
	readOnlyToken := connectorReadOnlyToken(t, router, client.ClientID)
	denied := httptest.NewRecorder()
	deniedReq := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"canvas_apply_ops","arguments":{"canvasId":"x","snapshotHash":"h","ops":[]}}}`))
	deniedReq.Header.Set("Content-Type", "application/json")
	deniedReq.Header.Set("Authorization", "Bearer "+readOnlyToken)
	router.ServeHTTP(denied, deniedReq)
	if !strings.Contains(denied.Body.String(), "SCOPE_DENIED") {
		t.Fatalf("只读令牌应被拒绝：%s", denied.Body.String())
	}
}

// connectorReadOnlyToken 走一遍只读授权，返回 access token。
func connectorReadOnlyToken(t *testing.T, router *gin.Engine, clientID string) string {
	t.Helper()
	verifier := strings.Repeat("read-only-verifier", 4)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	form := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://cloud.workbuddy.cn/connector/callback"},
		"response_type":         {"code"},
		"scope":                 {"canvas.read"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"decision":              {"approve"},
	}
	approveReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	approveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	approveReq.AddCookie(connectorTestSessionCookie())
	approveOut := httptest.NewRecorder()
	router.ServeHTTP(approveOut, approveReq)
	location, err := url.Parse(approveOut.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if code == "" {
		t.Fatalf("只读授权未拿到 code：%s", approveOut.Header().Get("Location"))
	}
	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	}
	tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenOut := httptest.NewRecorder()
	router.ServeHTTP(tokenOut, tokenReq)
	var tokens struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tokenOut.Body.Bytes(), &tokens); err != nil || tokens.AccessToken == "" {
		t.Fatalf("只读换票失败：%s", tokenOut.Body.String())
	}
	return tokens.AccessToken
}
