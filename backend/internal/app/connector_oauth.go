package app

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"yingce/backend/internal/model"
	"yingce/backend/internal/oauthserver"
	"yingce/backend/internal/repository"
)

// 连接器授权走标准 OAuth 2.1 授权码 + PKCE。WorkBuddy 云端是唯一调用方，
// 但服务端不依赖任何 WorkBuddy 专有字段，任何支持 DCR 的客户端都能注册。

const connectorClientNameFallback = "WorkBuddy Connector"

type ConnectorClientView struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	Scope                   string   `json:"scope"`
}

type ConnectorAuthorizeRequest struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	Scope               string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
}

// ConnectorAuthorizeTarget 是同意页要展示的信息，也是授权码落库前的校验结果。
// CodeChallenge 必须原样带回，同意页的提交表单要靠它重新走一遍校验。
type ConnectorAuthorizeTarget struct {
	ClientID            string
	ClientName          string
	RedirectURI         string
	Scopes              []string
	Scope               string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
}

type ConnectorTokenRequest struct {
	GrantType    string
	Code         string
	RedirectURI  string
	ClientID     string
	CodeVerifier string
	RefreshToken string
}

type ConnectorTokenResult struct {
	AccessToken  string
	TokenType    string
	ExpiresIn    int
	RefreshToken string
	Scope        string
}

// RegisterConnectorClient 实现 RFC 7591 动态客户端注册。
// 不签发 client_secret：公开客户端 + PKCE 已经足够，密钥反而会扩大泄露面。
func (s *Service) RegisterConnectorClient(name string, redirectURIs []string) (*ConnectorClientView, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = connectorClientNameFallback
	}
	if len([]rune(name)) > 120 {
		return nil, oauthserver.InvalidRequest("client_name 不能超过 120 个字符")
	}
	if len(redirectURIs) == 0 {
		return nil, oauthserver.InvalidRequest("redirect_uris 不能为空")
	}
	normalized := make([]string, 0, len(redirectURIs))
	for _, raw := range redirectURIs {
		uri := strings.TrimSpace(raw)
		if !validConnectorRedirectURI(uri) {
			return nil, oauthserver.InvalidRequest("redirect_uri 必须是不带片段和查询的 https 绝对地址：" + uri)
		}
		normalized = append(normalized, uri)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	client := &model.ConnectorOAuthClient{
		ID:                      newID(),
		Name:                    name,
		RedirectURIsJSON:        string(encoded),
		TokenEndpointAuthMethod: "none",
	}
	if err := s.repo.CreateConnectorOAuthClient(client); err != nil {
		return nil, err
	}
	return &ConnectorClientView{
		ClientID:                client.ID,
		ClientName:              client.Name,
		RedirectURIs:            normalized,
		TokenEndpointAuthMethod: client.TokenEndpointAuthMethod,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		Scope:                   strings.Join(oauthserver.Scopes, " "),
	}, nil
}

// ReviewConnectorAuthorization 校验授权请求并返回同意页需要的展示信息。
// 任何一项不合法都必须在渲染同意页之前失败，不能先让用户点同意再报错。
func (s *Service) ReviewConnectorAuthorization(input ConnectorAuthorizeRequest) (*ConnectorAuthorizeTarget, error) {
	client, redirectURI, scope, err := s.validateConnectorAuthorize(input)
	if err != nil {
		return nil, err
	}
	return &ConnectorAuthorizeTarget{
		ClientID:            client.ID,
		ClientName:          client.Name,
		RedirectURI:         redirectURI,
		Scopes:              oauthserver.SplitScopes(scope),
		Scope:               scope,
		State:               input.State,
		CodeChallenge:       strings.TrimSpace(input.CodeChallenge),
		CodeChallengeMethod: "S256",
	}, nil
}

// GrantConnectorAuthorization 生成一次性授权码。调用前用户必须已在画布登录并确认授权。
func (s *Service) GrantConnectorAuthorization(userID string, input ConnectorAuthorizeRequest) (*ConnectorAuthorizeTarget, string, error) {
	target, err := s.ReviewConnectorAuthorization(input)
	if err != nil {
		return nil, "", err
	}
	plain, hash, err := oauthserver.Secret()
	if err != nil {
		return nil, "", err
	}
	code := &model.ConnectorOAuthCode{
		CodeHash:            hash,
		ClientID:            target.ClientID,
		UserID:              userID,
		RedirectURI:         target.RedirectURI,
		Scopes:              target.Scope,
		CodeChallenge:       strings.TrimSpace(input.CodeChallenge),
		CodeChallengeMethod: "S256",
		ExpiresAt:           time.Now().Add(oauthserver.AuthorizationCodeTTL),
	}
	if err := s.repo.CreateConnectorOAuthCode(code); err != nil {
		return nil, "", err
	}
	return target, plain, nil
}

// ExchangeConnectorToken 完成授权码换票与刷新。两种 grant 都必须先校验客户端身份。
func (s *Service) ExchangeConnectorToken(input ConnectorTokenRequest) (*ConnectorTokenResult, error) {
	client, err := s.connectorClient(input.ClientID)
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(input.GrantType) {
	case "authorization_code":
		return s.exchangeConnectorAuthorizationCode(client, input)
	case "refresh_token":
		return s.exchangeConnectorRefreshToken(client, input)
	default:
		return nil, oauthserver.UnsupportedGrantType("只支持 authorization_code 与 refresh_token")
	}
}

func (s *Service) exchangeConnectorAuthorizationCode(client *model.ConnectorOAuthClient, input ConnectorTokenRequest) (*ConnectorTokenResult, error) {
	codeValue := strings.TrimSpace(input.Code)
	if codeValue == "" {
		return nil, oauthserver.InvalidRequest("缺少 code")
	}
	now := time.Now()
	code, err := s.repo.ConsumeConnectorOAuthCode(oauthserver.Hash(codeValue), now)
	if err != nil {
		if errors.Is(err, repository.ErrConnectorOAuthCodeInvalid) {
			return nil, oauthserver.InvalidGrant("授权码无效、已使用或已过期")
		}
		return nil, err
	}
	if code.ClientID != client.ID {
		return nil, oauthserver.InvalidGrant("授权码不属于该客户端")
	}
	redirectURI := strings.TrimSpace(input.RedirectURI)
	if redirectURI != "" && redirectURI != code.RedirectURI {
		return nil, oauthserver.InvalidGrant("redirect_uri 与授权请求不一致")
	}
	if !oauthserver.VerifyPKCE(strings.TrimSpace(input.CodeVerifier), code.CodeChallenge, code.CodeChallengeMethod) {
		return nil, oauthserver.InvalidGrant("code_verifier 校验失败")
	}
	return s.issueConnectorTokens(client.ID, code.UserID, code.Scopes, now)
}

func (s *Service) exchangeConnectorRefreshToken(client *model.ConnectorOAuthClient, input ConnectorTokenRequest) (*ConnectorTokenResult, error) {
	value := strings.TrimSpace(input.RefreshToken)
	if value == "" {
		return nil, oauthserver.InvalidRequest("缺少 refresh_token")
	}
	now := time.Now()
	token, err := s.repo.ConnectorOAuthToken(oauthserver.Hash(value), "refresh", now)
	if err != nil {
		if errors.Is(err, repository.ErrConnectorOAuthTokenInvalid) {
			return nil, oauthserver.InvalidGrant("refresh_token 无效或已过期，请重新授权")
		}
		return nil, err
	}
	if token.ClientID != client.ID {
		return nil, oauthserver.InvalidGrant("refresh_token 不属于该客户端")
	}
	// 刷新即轮换：旧 refresh token 立刻作废，避免同一份凭证被重复使用。
	if err := s.repo.RevokeConnectorOAuthToken(token.TokenHash, now); err != nil {
		return nil, err
	}
	return s.issueConnectorTokens(client.ID, token.UserID, token.Scopes, now)
}

func (s *Service) issueConnectorTokens(clientID, userID, scopes string, now time.Time) (*ConnectorTokenResult, error) {
	accessPlain, accessHash, err := oauthserver.Secret()
	if err != nil {
		return nil, err
	}
	refreshPlain, refreshHash, err := oauthserver.Secret()
	if err != nil {
		return nil, err
	}
	tokens := []*model.ConnectorOAuthToken{
		{
			TokenHash: accessHash,
			Kind:      "access",
			ClientID:  clientID,
			UserID:    userID,
			Scopes:    scopes,
			ExpiresAt: now.Add(oauthserver.AccessTokenTTL),
		},
		{
			TokenHash: refreshHash,
			Kind:      "refresh",
			ClientID:  clientID,
			UserID:    userID,
			Scopes:    scopes,
			ExpiresAt: now.Add(oauthserver.RefreshTokenTTL),
		},
	}
	for _, token := range tokens {
		if err := s.repo.CreateConnectorOAuthToken(token); err != nil {
			return nil, err
		}
	}
	return &ConnectorTokenResult{
		AccessToken:  accessPlain,
		TokenType:    "Bearer",
		ExpiresIn:    int(oauthserver.AccessTokenTTL.Seconds()),
		RefreshToken: refreshPlain,
		Scope:        scopes,
	}, nil
}

// ConnectorUserForToken 把 Bearer token 解析成用户。状态不是 active 的账号立即拒绝，
// 否则停用账号仍能通过已签发的令牌继续操作画布。
func (s *Service) ConnectorUserForToken(plain string) (*model.User, string, error) {
	value := strings.TrimSpace(plain)
	if value == "" {
		return nil, "", repository.ErrConnectorOAuthTokenInvalid
	}
	token, err := s.repo.ConnectorOAuthToken(oauthserver.Hash(value), "access", time.Now())
	if err != nil {
		return nil, "", err
	}
	user, err := s.repo.User(token.UserID)
	if err != nil {
		return nil, "", err
	}
	if user.Status != model.UserStatusActive {
		return nil, "", Forbidden("账号已停用")
	}
	return user, token.Scopes, nil
}

func (s *Service) validateConnectorAuthorize(input ConnectorAuthorizeRequest) (*model.ConnectorOAuthClient, string, string, error) {
	client, err := s.connectorClient(input.ClientID)
	if err != nil {
		return nil, "", "", err
	}
	if responseType := strings.TrimSpace(input.ResponseType); responseType != "code" {
		return nil, "", "", oauthserver.InvalidRequest("response_type 只支持 code")
	}
	redirectURI := strings.TrimSpace(input.RedirectURI)
	registered, err := decodeConnectorRedirectURIs(client.RedirectURIsJSON)
	if err != nil {
		return nil, "", "", err
	}
	if !containsString(registered, redirectURI) {
		return nil, "", "", oauthserver.InvalidRequest("redirect_uri 未在该客户端注册")
	}
	if strings.TrimSpace(input.CodeChallenge) == "" {
		return nil, "", "", oauthserver.InvalidRequest("缺少 code_challenge，必须使用 PKCE")
	}
	if method := strings.TrimSpace(input.CodeChallengeMethod); method != "S256" {
		return nil, "", "", oauthserver.InvalidRequest("code_challenge_method 只支持 S256")
	}
	scope, err := oauthserver.NormalizeScopes(input.Scope)
	if err != nil {
		return nil, "", "", err
	}
	return client, redirectURI, scope, nil
}

func (s *Service) connectorClient(clientID string) (*model.ConnectorOAuthClient, error) {
	id := strings.TrimSpace(clientID)
	if id == "" {
		return nil, oauthserver.InvalidClient("缺少 client_id")
	}
	client, err := s.repo.ConnectorOAuthClient(id)
	if err != nil {
		return nil, oauthserver.InvalidClient("客户端未注册")
	}
	return client, nil
}

func decodeConnectorRedirectURIs(raw string) ([]string, error) {
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil {
		return nil, err
	}
	return uris, nil
}

func validConnectorRedirectURI(value string) bool {
	if value == "" {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.Fragment != "" || parsed.RawQuery != "" {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	// 本地联调允许回环地址，生产注册的都是 https 回调。
	if parsed.Scheme != "http" {
		return false
	}
	host := parsed.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
