package repository

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"yingce/backend/internal/model"
)

var ErrConnectorOAuthCodeInvalid = errors.New("授权码无效、已使用或已过期")

var ErrConnectorOAuthTokenInvalid = errors.New("令牌无效、已撤销或已过期")

func (r *Repository) CreateConnectorOAuthClient(client *model.ConnectorOAuthClient) error {
	return r.db.Create(client).Error
}

func (r *Repository) ConnectorOAuthClient(id string) (*model.ConnectorOAuthClient, error) {
	var client model.ConnectorOAuthClient
	if err := r.db.First(&client, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &client, nil
}

func (r *Repository) CreateConnectorOAuthCode(code *model.ConnectorOAuthCode) error {
	return r.db.Create(code).Error
}

// ConsumeConnectorOAuthCode 用一条带条件的 UPDATE 完成"取用即作废"：
// 并发换票时只有一个事务能把 consumed_at 从 NULL 改成时间，其余全部失败。
func (r *Repository) ConsumeConnectorOAuthCode(codeHash string, now time.Time) (*model.ConnectorOAuthCode, error) {
	var code model.ConnectorOAuthCode
	err := r.Transaction(func(tx *Repository) error {
		result := tx.db.Model(&model.ConnectorOAuthCode{}).
			Where("code_hash = ? AND consumed_at IS NULL AND expires_at > ?", codeHash, now).
			Update("consumed_at", now)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrConnectorOAuthCodeInvalid
		}
		return tx.db.First(&code, "code_hash = ?", codeHash).Error
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrConnectorOAuthCodeInvalid
		}
		return nil, err
	}
	return &code, nil
}

func (r *Repository) CreateConnectorOAuthToken(token *model.ConnectorOAuthToken) error {
	return r.db.Create(token).Error
}

// ConnectorOAuthToken 只返回仍然有效的令牌；过期与撤销在这里一并过滤，
// 调用方拿到记录就可以直接信任。
func (r *Repository) ConnectorOAuthToken(tokenHash string, kind string, now time.Time) (*model.ConnectorOAuthToken, error) {
	var token model.ConnectorOAuthToken
	err := r.db.First(&token, "token_hash = ? AND kind = ? AND revoked_at IS NULL AND expires_at > ?", tokenHash, kind, now).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrConnectorOAuthTokenInvalid
		}
		return nil, err
	}
	return &token, nil
}

func (r *Repository) RevokeConnectorOAuthToken(tokenHash string, now time.Time) error {
	return r.db.Model(&model.ConnectorOAuthToken{}).
		Where("token_hash = ? AND revoked_at IS NULL", tokenHash).
		Update("revoked_at", now).Error
}

// RevokeConnectorOAuthTokensForUser 在用户断开连接时清空该客户端下的全部令牌。
func (r *Repository) RevokeConnectorOAuthTokensForUser(userID, clientID string, now time.Time) error {
	return r.db.Model(&model.ConnectorOAuthToken{}).
		Where("user_id = ? AND client_id = ? AND revoked_at IS NULL", userID, clientID).
		Update("revoked_at", now).Error
}

// DeleteExpiredConnectorOAuthArtifacts 清理过期数据，由启动维护流程调用。
func (r *Repository) DeleteExpiredConnectorOAuthArtifacts(now time.Time) error {
	if err := r.db.Where("expires_at < ?", now).Delete(&model.ConnectorOAuthCode{}).Error; err != nil {
		return err
	}
	return r.db.Where("expires_at < ?", now).Delete(&model.ConnectorOAuthToken{}).Error
}
