package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// HodlHodlInstructionMapping binds a local receiving payment method to the
// HodlHodl payment-method instruction (our payout details saved on HodlHodl)
// that is sent to the buyer when we take a HodlHodl buy offer.
type HodlHodlInstructionMapping struct {
	ID                      int64     `gorm:"primaryKey" json:"id"`
	LocalAccountID          int64     `json:"local_account_id"`
	PaymentMethodName       string    `json:"payment_method_name"`
	HodlHodlInstructionID   string    `gorm:"column:hodlhodl_instruction_id" json:"hodlhodl_instruction_id"`
	HodlHodlPaymentMethodID string    `gorm:"column:hodlhodl_payment_method_id" json:"hodlhodl_payment_method_id"`
	HodlHodlInstructionName string    `gorm:"column:hodlhodl_instruction_name" json:"hodlhodl_instruction_name"`
	CreatedAt               time.Time `json:"created_at"`
	UpdatedAt               time.Time `json:"updated_at"`
}

func (HodlHodlInstructionMapping) TableName() string { return "hodlhodl_payment_instruction_mappings" }

// GetHodlHodlInstructionMapping returns the mapping for an active, linked
// catalog payment method, or nil when none is stored.
func (r *TransactionRepository) GetHodlHodlInstructionMapping(ctx context.Context, method string) (*HodlHodlInstructionMapping, error) {
	method = strings.TrimSpace(method)
	if method == "" {
		return nil, nil
	}
	var rows []HodlHodlInstructionMapping
	err := r.db.WithContext(ctx).
		Table("hodlhodl_payment_instruction_mappings AS m").Select("m.*").
		Joins("JOIN payment_methods AS p ON lower(p.name) = lower(m.payment_method_name) AND p.account_id = m.local_account_id AND p.is_active").
		Where("lower(m.payment_method_name) = lower(?)", method).
		Limit(2).Find(&rows).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load hodlhodl instruction mapping: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("ambiguous HodlHodl instruction mapping for %s", method)
	}
	return &rows[0], nil
}

// ListHodlHodlInstructionMappings returns every stored mapping.
func (r *TransactionRepository) ListHodlHodlInstructionMappings(ctx context.Context) ([]HodlHodlInstructionMapping, error) {
	var rows []HodlHodlInstructionMapping
	if err := r.db.WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list hodlhodl instruction mappings: %w", err)
	}
	return rows, nil
}

// UpsertHodlHodlInstructionMapping stores or replaces the instruction for a
// local account's payment method.
func (r *TransactionRepository) UpsertHodlHodlInstructionMapping(ctx context.Context, mapping HodlHodlInstructionMapping) (*HodlHodlInstructionMapping, error) {
	now := time.Now().UTC()
	mapping.PaymentMethodName = strings.TrimSpace(mapping.PaymentMethodName)
	mapping.HodlHodlInstructionID = strings.TrimSpace(mapping.HodlHodlInstructionID)
	if mapping.LocalAccountID <= 0 || mapping.PaymentMethodName == "" || mapping.HodlHodlInstructionID == "" {
		return nil, fmt.Errorf("hodlhodl instruction mapping is incomplete")
	}
	mapping.ID = 0
	mapping.UpdatedAt = now
	mapping.CreatedAt = now
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "local_account_id"}, {Name: "payment_method_name"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"hodlhodl_instruction_id", "hodlhodl_payment_method_id", "hodlhodl_instruction_name", "updated_at",
		}),
	}).Create(&mapping).Error; err != nil {
		return nil, fmt.Errorf("upsert hodlhodl instruction mapping: %w", err)
	}
	return r.GetHodlHodlInstructionMapping(ctx, mapping.PaymentMethodName)
}

// LinkedPaymentMethod is an active catalog method linked to a local account.
type LinkedPaymentMethod struct {
	ID              int64
	Name            string
	Category        string
	AccountID       int64
	AccountProvider string
	Sources         []string
	Currencies      []string
}

// ListLinkedPaymentMethods returns active catalog methods linked to an active
// local receiving account.
func (r *TransactionRepository) ListLinkedPaymentMethods(ctx context.Context) ([]LinkedPaymentMethod, error) {
	var rows []struct {
		PaymentMethod
		AccountProvider string `gorm:"column:account_provider"`
	}
	if err := r.db.WithContext(ctx).
		Table("payment_methods AS pm").
		Select("pm.*, a.provider AS account_provider").
		Joins("JOIN accounts AS a ON a.id = pm.account_id AND a.is_active").
		Where("pm.is_active").
		Order("pm.name").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list linked payment methods: %w", err)
	}
	out := make([]LinkedPaymentMethod, 0, len(rows))
	for _, row := range rows {
		if row.AccountID == nil {
			continue
		}
		out = append(out, LinkedPaymentMethod{
			ID: row.ID, Name: row.Name, Category: row.Category, AccountID: *row.AccountID,
			AccountProvider: row.AccountProvider,
			Sources:         append([]string(nil), row.Sources...),
			Currencies:      append([]string(nil), row.Currencies...),
		})
	}
	return out, nil
}

// ActiveChatTemplate is an active, non-empty bid-side chat template.
type ActiveChatTemplate struct {
	Exchange          string
	PaymentMethodName string
	Template          string
}

// ListActiveBidChatTemplates returns every active, non-empty bid-side template.
func (r *TransactionRepository) ListActiveBidChatTemplates(ctx context.Context) ([]ActiveChatTemplate, error) {
	var rows []ActiveChatTemplate
	if err := r.db.WithContext(ctx).Raw(`
		SELECT t.exchange::text AS exchange, pm.name AS payment_method_name, t.template
		FROM payment_method_chat_templates t
		JOIN payment_methods pm ON pm.id = t.payment_method_id
		WHERE t.is_active AND t.trade_direction = 'bid' AND btrim(t.template) <> ''
	`).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list chat templates: %w", err)
	}
	return rows, nil
}
