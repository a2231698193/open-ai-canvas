package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// 授权页常被客户端用内嵌 WebView 打开，会带 Origin；这类浏览器端点不能按 API 白名单拒绝，
// 否则用户点了「连接」只会看到「不允许的跨域来源」。
func TestConnectorBrowserPathsSkipCORSPolicy(t *testing.T) {
	t.Setenv("CANVAS_CORS_ORIGINS", "https://creator.example.com")
	middleware, err := cors()
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware)
	router.GET("/oauth/authorize", func(c *gin.Context) { c.String(http.StatusOK, "consent") })
	router.GET("/.well-known/oauth-authorization-server", func(c *gin.Context) { c.String(http.StatusOK, "{}") })
	router.GET("/api/canvas-projects", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	for _, path := range []string{"/oauth/authorize", "/.well-known/oauth-authorization-server"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "https://cloud.workbuddy.cn")
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != http.StatusOK {
			t.Fatalf("%s 不应被跨域策略拦截，实际 %d %s", path, out.Code, out.Body.String())
		}
	}

	// 业务 API 仍然必须拒绝未登记来源，避免这条豁免把别的接口一起放开。
	req := httptest.NewRequest(http.MethodGet, "/api/canvas-projects", nil)
	req.Header.Set("Origin", "https://cloud.workbuddy.cn")
	out := httptest.NewRecorder()
	router.ServeHTTP(out, req)
	if out.Code != http.StatusForbidden {
		t.Fatalf("业务接口仍应拒绝未登记来源，实际 %d", out.Code)
	}
}
