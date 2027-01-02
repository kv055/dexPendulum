package db

import (
	"context"
	"fmt"
	"time"

	"commons/peach"

	"gorm.io/gorm"
)

const peachNonceClaimTimeout = 10 * time.Second

// PeachNonceGuard records in PostgreSQL which session each Peach seller nonce
// may sign. The record outlives restarts and is shared by every process.
type PeachNonceGuard struct {
	db *gorm.DB
}

// NewPeachNonceGuard creates a durable nonce guard.
func NewPeachNonceGuard(database *gorm.DB) *PeachNonceGuard {
	return &PeachNonceGuard{db: database}
}

// ClaimNonceSession binds the nonce to session, or confirms an earlier claim of
// the same session. Any storage failure is an error, so nothing gets signed
// without a record. The insert commits before the read: when two workers race,
// both see the single row that won.
func (g *PeachNonceGuard) ClaimNonceSession(session peach.NonceSession) error {
	if g == nil || g.db == nil {
		return fmt.Errorf("%w: database is not configured", peach.ErrNonceClaimUnavailable)
	}
	if session.SellerPublicNonce == "" || session.BuyerPublicNonce == "" || session.MsgHex == "" {
		return fmt.Errorf("peach: incomplete nonce session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), peachNonceClaimTimeout)
	defer cancel()

	if err := g.db.WithContext(ctx).Exec(`
		INSERT INTO peach_nonce_claims (seller_public_nonce, buyer_public_nonce, message_hash)
		VALUES (?, ?, ?)
		ON CONFLICT (seller_public_nonce) DO NOTHING
	`, session.SellerPublicNonce, session.BuyerPublicNonce, session.MsgHex).Error; err != nil {
		return fmt.Errorf("%w: %w", peach.ErrNonceClaimUnavailable, err)
	}
	var matches []bool
	if err := g.db.WithContext(ctx).Raw(`
		SELECT buyer_public_nonce = ? AND message_hash = ?
		FROM peach_nonce_claims
		WHERE seller_public_nonce = ?
	`, session.BuyerPublicNonce, session.MsgHex, session.SellerPublicNonce).Scan(&matches).Error; err != nil {
		return fmt.Errorf("%w: %w", peach.ErrNonceClaimUnavailable, err)
	}
	if len(matches) != 1 {
		return fmt.Errorf("%w: claim is missing after it was stored", peach.ErrNonceClaimUnavailable)
	}
	if !matches[0] {
		return peach.ErrNonceAlreadyUsed
	}
	return nil
}
