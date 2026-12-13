package store

import "time"

// PrintReceipt 保存提交前占位和执行回执，不保存标签原文或认证信息。
type PrintReceipt struct {
	Key       string `gorm:"primaryKey;size:64;column:receipt_key"`
	Scope     string `gorm:"size:64;index:idx_print_sync,priority:1"`
	Digest    string `gorm:"size:64"`
	JobID     int
	JobCode   string `gorm:"size:128"`
	Outcome   string `gorm:"size:16"`
	Detail    string `gorm:"type:text"`
	Message   string `gorm:"type:text"`
	Pending   bool   `gorm:"index:idx_print_sync,priority:2"`
	UpdatedAt time.Time
}
