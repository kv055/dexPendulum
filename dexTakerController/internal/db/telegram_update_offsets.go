package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TelegramUpdateOffset is the persisted getUpdates position for one bot. The
// table is created by dexUnifiedApi/db/migrations/20261218130000_telegram_update_offsets.sql.
type TelegramUpdateOffset struct {
	BotID      int64     `gorm:"column:bot_id;primaryKey;autoIncrement:false"`
	NextOffset int64     `gorm:"column:next_offset"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName returns the database table name for the model.
func (TelegramUpdateOffset) TableName() string { return "telegram_update_offsets" }

// TelegramUpdateOffsetRepository implements telegram.OffsetStore on Postgres.
type TelegramUpdateOffsetRepository struct {
	db *gorm.DB
}

// NewTelegramUpdateOffsetRepository creates a repository.
func NewTelegramUpdateOffsetRepository(db *gorm.DB) *TelegramUpdateOffsetRepository {
	return &TelegramUpdateOffsetRepository{db: db}
}

// LoadOffset returns the stored next offset for botID.
func (r *TelegramUpdateOffsetRepository) LoadOffset(ctx context.Context, botID int64) (int64, bool, error) {
	var row TelegramUpdateOffset
	err := r.db.WithContext(ctx).Where("bot_id = ?", botID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("load telegram update offset: %w", err)
	}
	return row.NextOffset, true, nil
}

// SaveOffset upserts the next offset for botID.
func (r *TelegramUpdateOffsetRepository) SaveOffset(ctx context.Context, botID, offset int64) error {
	row := TelegramUpdateOffset{BotID: botID, NextOffset: offset, UpdatedAt: time.Now().UTC()}
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "bot_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"next_offset", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		return fmt.Errorf("save telegram update offset: %w", err)
	}
	return nil
}
