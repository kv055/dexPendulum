package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// PreTradeSettings are operator switches for the pre-trade gate. They live on
// the transactional_liquidity_settings singleton row but are read and written
// separately, so toggling them never bumps the routing config_version.
type PreTradeSettings struct {
	// RequirePaymentNotifications makes the "Payment notification channels"
	// check block trading when the fiat-controller cannot see payments. Off
	// turns that check into a non-blocking warning; fiat arrival is then
	// confirmed manually.
	RequirePaymentNotifications bool `json:"require_payment_notifications"`
}

// PreTradeSettingsRepository reads and writes PreTradeSettings.
type PreTradeSettingsRepository struct{ db *gorm.DB }

func NewPreTradeSettingsRepository(db *gorm.DB) *PreTradeSettingsRepository {
	return &PreTradeSettingsRepository{db: db}
}

// Get returns the current settings. A missing singleton row yields the
// defaults (notifications required).
func (r *PreTradeSettingsRepository) Get(ctx context.Context) (PreTradeSettings, error) {
	var required bool
	err := r.db.WithContext(ctx).Raw(
		`SELECT require_payment_notifications FROM transactional_liquidity_settings WHERE id = ?`,
		transactionalLiquidityRowID,
	).Row().Scan(&required)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PreTradeSettings{RequirePaymentNotifications: true}, nil
		}
		return PreTradeSettings{}, fmt.Errorf("load pre-trade settings: %w", err)
	}
	return PreTradeSettings{RequirePaymentNotifications: required}, nil
}

// SetRequirePaymentNotifications stores the switch and returns the result.
func (r *PreTradeSettingsRepository) SetRequirePaymentNotifications(ctx context.Context, required bool) (PreTradeSettings, error) {
	err := r.db.WithContext(ctx).Exec(`
		INSERT INTO transactional_liquidity_settings (id, require_payment_notifications)
		VALUES (?, ?)
		ON CONFLICT (id) DO UPDATE SET require_payment_notifications = EXCLUDED.require_payment_notifications
	`, transactionalLiquidityRowID, required).Error
	if err != nil {
		return PreTradeSettings{}, fmt.Errorf("update pre-trade settings: %w", err)
	}
	return r.Get(ctx)
}

// PaymentNotificationsRequired satisfies pretrade.PaymentNotificationPolicy.
func (r *PreTradeSettingsRepository) PaymentNotificationsRequired(ctx context.Context) (bool, error) {
	settings, err := r.Get(ctx)
	if err != nil {
		return true, err
	}
	return settings.RequirePaymentNotifications, nil
}
