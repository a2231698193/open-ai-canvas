// Package oauthserver 实现 WorkBuddy 连接器所需的 OAuth 2.1 授权服务端协议部分：
// 元数据文档、PKCE 校验、一次性密钥生成与 scope 归一化。
// 这里不碰数据库，也不读请求上下文，便于单独测试。
package oauthserver

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	ScopeRead     = "canvas.read"
	ScopeWrite    = "canvas.write"
	ScopeGenerate = "canvas.generate"
)

const (
	// AccessTokenTTL 决定 WorkBuddy 云端多久换一次票；刷新由 refresh token 完成。
	AccessTokenTTL = 2 * time.Hour
	// RefreshTokenTTL 按平台建议不短于 30 天，减少用户重复授权。
	RefreshTokenTTL      = 30 * 24 * time.Hour
	AuthorizationCodeTTL = 10 * time.Minute
)

// Scopes 是连接器对外声明的全部权限，工具按归属校验，不给通配。
var Scopes = []string{ScopeRead, ScopeWrite, ScopeGenerate}

// ProtectedResourceMetadata 对应 RFC 9728，描述受保护资源与授权服务器位置。
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// AuthorizationServerMetadata 对应 RFC 8414，只声明实际实现的能力。
type AuthorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

// Error 是可直接投影成 RFC 6749 错误响应的协议错误。
type Error struct {
	Code        string
	Description string
}

func (e *Error) Error() string {
	if e.Description == "" {
		return e.Code
	}
	return e.Code + ": " + e.Description
}

func InvalidRequest(description string) *Error {
	return &Error{Code: "invalid_request", Description: description}
}

func InvalidClient(description string) *Error {
	return &Error{Code: "invalid_client", Description: description}
}

func InvalidGrant(description string) *Error {
	return &Error{Code: "invalid_grant", Description: description}
}

func InvalidScope(description string) *Error {
	return &Error{Code: "invalid_scope", Description: description}
}

func UnsupportedGrantType(description string) *Error {
	return &Error{Code: "unsupported_grant_type", Description: description}
}

// WriteError 输出错误响应。协议错误必须是 400/401 级别，不能包装成 200。
func WriteError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	body := `{"error":"` + escapeJSON(code) + `"`
	if description != "" {
		body += `,"error_description":"` + escapeJSON(description) + `"`
	}
	body += "}"
	_, _ = w.Write([]byte(body))
}

// BearerChallenge 供 401 响应携带 resource_metadata，客户端据此发现授权服务器。
func BearerChallenge(resourceMetadataURL string) string {
	if resourceMetadataURL == "" {
		return "Bearer"
	}
	return `Bearer resource_metadata="` + resourceMetadataURL + `"`
}

// Secret 生成一次性明文凭证与其哈希。明文只返回一次，落库只存哈希。
func Secret() (plain string, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(buf)
	return plain, Hash(plain), nil
}

func Hash(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// VerifyPKCE 只接受 S256。plain 会让授权码在链路里等同明文凭证，直接拒绝。
func VerifyPKCE(verifier, challenge, method string) bool {
	if strings.TrimSpace(verifier) == "" || strings.TrimSpace(challenge) == "" {
		return false
	}
	if method != "" && method != "S256" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// NormalizeScopes 把请求的 scope 收敛到声明集合：去重、保序、拒绝未知项。
// 未声明时给最小只读权限，避免默认拿到写和生成。
func NormalizeScopes(raw string) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ScopeRead, nil
	}
	seen := make(map[string]bool, len(fields))
	ordered := make([]string, 0, len(fields))
	for _, field := range fields {
		if !knownScope(field) {
			return "", InvalidScope("不支持的权限范围：" + field)
		}
		if seen[field] {
			continue
		}
		seen[field] = true
		ordered = append(ordered, field)
	}
	return strings.Join(ordered, " "), nil
}

func SplitScopes(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// HasScope 判断已授予的 scope 是否覆盖某个工具需要的权限。
func HasScope(granted, need string) bool {
	if need == "" {
		return true
	}
	for _, scope := range strings.Fields(granted) {
		if scope == need {
			return true
		}
	}
	return false
}

func knownScope(value string) bool {
	for _, scope := range Scopes {
		if scope == value {
			return true
		}
	}
	return false
}

func escapeJSON(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return replacer.Replace(value)
}
