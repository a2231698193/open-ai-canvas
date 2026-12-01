package model

import "time"

// ConnectorOAuthClient 是 WorkBuddy 云端按 RFC 7591 动态注册出来的客户端。
// 只保存注册结果，不保存任何用户凭证；client_secret 不签发（token_endpoint_auth_method 固定 none）。
type ConnectorOAuthClient struct {
	ID                      string `gorm:"primaryKey;size:64"`
	Name                    string `gorm:"size:200;not null"`
	RedirectURIsJSON        string `gorm:"type:text;not null"`
	TokenEndpointAuthMethod string `gorm:"size:32;not null;default:none"`
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// ConnectorOAuthCode 是一次性授权码。只存哈希，明文只在重定向里出现一次。
// ConsumedAt 是唯一消费标记：并发换票时只有把 NULL 改成时间的那次成功。
type ConnectorOAuthCode struct {
	CodeHash            string    `gorm:"primaryKey;size:64"`
	ClientID            string    `gorm:"size:64;index;not null"`
	UserID              string    `gorm:"size:36;index;not null"`
	RedirectURI         string    `gorm:"type:text;not null"`
	Scopes              string    `gorm:"size:200;not null"`
	CodeChallenge       string    `gorm:"size:128;not null"`
	CodeChallengeMethod string    `gorm:"size:16;not null"`
	ExpiresAt           time.Time `gorm:"index;not null"`
	ConsumedAt          *time.Time
	CreatedAt           time.Time
}

// ConnectorOAuthToken 同时承载 access 与 refresh token，两者都只存哈希。
// Kind 取 access / refresh；撤销只打 RevokedAt，不做物理删除，便于排查授权问题。
type ConnectorOAuthToken struct {
	TokenHash string     `gorm:"primaryKey;size:64"`
	Kind      string     `gorm:"size:16;index;not null"`
	ClientID  string     `gorm:"size:64;index;not null"`
	UserID    string     `gorm:"size:36;index;not null"`
	Scopes    string     `gorm:"size:200;not null"`
	ExpiresAt time.Time  `gorm:"index;not null"`
	RevokedAt *time.Time `gorm:"index"`
	CreatedAt time.Time
}
