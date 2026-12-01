package repository

import "yingce/backend/internal/model"

// CreateCanvasProject 只负责落一张画布记录。画布内容由调用方给出，
// 空画布用 {"nodes":[],"connections":[]}，与网页端首次同步的形态一致。
func (r *Repository) CreateCanvasProject(project *model.CanvasProject) error {
	return r.db.Create(project).Error
}
