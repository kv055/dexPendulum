package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// ErrInvalidFiatEvidence indicates transactions.dex_fiat_arrival is missing,
// malformed, or inconsistent with the transaction / linked payment account.
// The release worker must never submit a BTC release when this error occurs.
var ErrInvalidFiatEvidence = errors.New("invalid or missing fiat arrival evidence")

// FiatArrivalEvidence captures the durable fields verified before BTC release.
type FiatArrivalEvidence struct {
	Source            string                `json:"source"`
	Operator          string                `json:"operator,omitempty"`
	Timestamp         *time.Time            `json:"timestamp,omitempty"`
	Note              string                `json:"note,omitempty"`
	Provider          string                `json:"provider,omitempty"`
	SourceEventID     string                `json:"source_event_id,omitempty"`
	RawMessageHash    string                `json:"raw_message_hash,omitempty"`
	ApprovalRequestID int64                 `json:"approval_request_id,omitempty"`
	PaymentEventID    int64                 `json:"payment_event_id,omitempty"`
	AccountID         int64                 `json:"account_id,omitempty"`
	AccountProvider   string                `json:"account_provider,omitempty"`
	AmountMinor       int64                 `json:"amount_minor,omitempty"`
	Currency          string                `json:"currency,omitempty"`
	RequiredChannels  []string              `json:"required_channels,omitempty"`
	ConfirmedChannels []string              `json:"confirmed_channels,omitempty"`
	MatchedTx         *FiatArrivalMatchedTx `json:"matched_tx,omitempty"`
}

// FiatArrivalMatchedTx links notification evidence back to the transaction row.
type FiatArrivalMatchedTx struct {
	ID            uint   `json:"id"`
	PaymentMethod string `json:"payment_method,omitempty"`
}

// ValidateFiatArrivalEvidence performs independent structural and transaction
// consistency checks on tx.DexFiatArrival prior to submitting a DEX BTC release.
func ValidateFiatArrivalEvidence(tx *Transaction) (*FiatArrivalEvidence, error) {
	if tx == nil {
		return nil, fmt.Errorf("%w: transaction is nil", ErrInvalidFiatEvidence)
	}
	raw := strings.TrimSpace(string(tx.DexFiatArrival))
	if raw == "" || raw == "null" || raw == "{}" {
		return nil, fmt.Errorf("%w: dex_fiat_arrival is empty", ErrInvalidFiatEvidence)
	}
	var ev FiatArrivalEvidence
	if err := json.Unmarshal(tx.DexFiatArrival, &ev); err != nil {
		return nil, fmt.Errorf("%w: malformed dex_fiat_arrival JSON: %v", ErrInvalidFiatEvidence, err)
	}
	source := strings.ToLower(strings.TrimSpace(ev.Source))
	ev.Source = source

	switch source {
	case ManualFiatSource:
		op := strings.TrimSpace(ev.Operator)
		if op == "" || strings.EqualFold(op, "unknown") {
			return nil, fmt.Errorf("%w: manual fiat confirmation is missing operator identity", ErrInvalidFiatEvidence)
		}
		if ev.Timestamp == nil || ev.Timestamp.IsZero() {
			return nil, fmt.Errorf("%w: manual fiat confirmation is missing timestamp", ErrInvalidFiatEvidence)
		}
		now := time.Now().UTC()
		if ev.Timestamp.After(now.Add(5 * time.Minute)) {
			return nil, fmt.Errorf("%w: manual fiat confirmation timestamp is in the future", ErrInvalidFiatEvidence)
		}
		if !tx.CreatedAt.IsZero() && ev.Timestamp.Before(tx.CreatedAt.Add(-5*time.Minute)) {
			return nil, fmt.Errorf("%w: manual fiat confirmation timestamp predates transaction creation", ErrInvalidFiatEvidence)
		}
		return &ev, nil

	case "push", "email":
		if ev.MatchedTx == nil || ev.MatchedTx.ID == 0 || (tx.ID > 0 && ev.MatchedTx.ID != tx.ID) {
			return nil, fmt.Errorf("%w: notification evidence matched_tx.id does not match transaction %d", ErrInvalidFiatEvidence, tx.ID)
		}
		if ev.AmountMinor <= 0 {
			return nil, fmt.Errorf("%w: notification evidence amount_minor must be positive", ErrInvalidFiatEvidence)
		}
		if tx.FiatAmount > 0 {
			wantMinor := int64(math.Round(tx.FiatAmount * 100))
			if ev.AmountMinor != wantMinor {
				return nil, fmt.Errorf("%w: notification evidence amount_minor %d does not match transaction fiat amount %d", ErrInvalidFiatEvidence, ev.AmountMinor, wantMinor)
			}
		}
		currency := strings.TrimSpace(ev.Currency)
		if currency == "" {
			return nil, fmt.Errorf("%w: notification evidence currency is missing", ErrInvalidFiatEvidence)
		}
		if strings.TrimSpace(tx.FiatCurrency) != "" && !strings.EqualFold(currency, strings.TrimSpace(tx.FiatCurrency)) {
			return nil, fmt.Errorf("%w: notification evidence currency %q does not match transaction currency %q", ErrInvalidFiatEvidence, currency, tx.FiatCurrency)
		}
		if strings.TrimSpace(ev.Provider) == "" {
			return nil, fmt.Errorf("%w: notification evidence provider is missing", ErrInvalidFiatEvidence)
		}
		if strings.TrimSpace(ev.SourceEventID) == "" && strings.TrimSpace(ev.RawMessageHash) == "" {
			return nil, fmt.Errorf("%w: notification evidence lacks source_event_id and raw_message_hash", ErrInvalidFiatEvidence)
		}
		if pm := strings.TrimSpace(tx.PaymentMethod); pm != "" {
			evPM := strings.TrimSpace(ev.MatchedTx.PaymentMethod)
			if evPM == "" || !strings.EqualFold(evPM, pm) {
				return nil, fmt.Errorf("%w: notification evidence payment_method %q does not match transaction payment_method %q", ErrInvalidFiatEvidence, evPM, pm)
			}
		}
		if len(ev.RequiredChannels) > 0 {
			for _, req := range ev.RequiredChannels {
				if !containsFold(ev.ConfirmedChannels, req) {
					return nil, fmt.Errorf("%w: required notification channel %q is not present in confirmed_channels", ErrInvalidFiatEvidence, req)
				}
			}
		}
		return &ev, nil

	default:
		return nil, fmt.Errorf("%w: unsupported fiat confirmation source %q", ErrInvalidFiatEvidence, ev.Source)
	}
}

// VerifyFiatArrivalEvidence validates tx.DexFiatArrival structurally and, for
// notification-based confirmations on PostgreSQL, cross-checks the linked
// payment account and durable confirmation rows before BTC release.
func (r *TransactionRepository) VerifyFiatArrivalEvidence(ctx context.Context, tx *Transaction) error {
	ev, err := ValidateFiatArrivalEvidence(tx)
	if err != nil {
		return err
	}
	pinned, err := r.verifyReceivingAccount(ctx, tx)
	if err != nil {
		return err
	}
	if ev.AccountID != pinned {
		return fmt.Errorf("%w: evidence does not belong to original receiving account", ErrInvalidFiatEvidence)
	}
	if ev.Source == ManualFiatSource {
		return nil
	}

	// Verify the linked payment account for notification-based confirmations.
	if strings.TrimSpace(tx.PaymentMethod) == "" {
		return fmt.Errorf("%w: transaction %d has no payment_method for notification-based confirmation", ErrInvalidFiatEvidence, tx.ID)
	}
	var accountID int64
	var accountProvider string
	var channelsRaw sql.NullString
	err = r.db.WithContext(ctx).Raw(`
		SELECT a.id, COALESCE(a.provider::text, ''),
		       COALESCE(array_to_string(a.notification_channels::text[], ','), '')
		FROM payment_methods pm
		JOIN accounts a ON a.id = pm.account_id AND a.is_active
		WHERE lower(pm.name) = lower(?) AND pm.is_active
		LIMIT 1
	`, tx.PaymentMethod).Row().Scan(&accountID, &accountProvider, &channelsRaw)
	if err != nil {
		return fmt.Errorf("%w: cannot resolve active payment account for %q: %v", ErrInvalidFiatEvidence, tx.PaymentMethod, err)
	}
	if ev.AccountID > 0 && ev.AccountID != accountID {
		return fmt.Errorf("%w: evidence account_id %d does not match linked payment account %d", ErrInvalidFiatEvidence, ev.AccountID, accountID)
	}
	if !sameFiatProvider(ev.Provider, accountProvider) {
		return fmt.Errorf("%w: evidence provider %q does not match linked account provider %q", ErrInvalidFiatEvidence, ev.Provider, accountProvider)
	}
	if strings.TrimSpace(ev.AccountProvider) != "" && !sameFiatProvider(ev.AccountProvider, accountProvider) {
		return fmt.Errorf("%w: evidence account_provider %q does not match linked account provider %q", ErrInvalidFiatEvidence, ev.AccountProvider, accountProvider)
	}

	// Independently verify durable channel confirmations for this transaction.
	// Always fail closed on query/schema errors rather than probing with to_regclass.
	required := splitNotificationChannels(channelsRaw.String)
	if len(required) == 0 {
		return fmt.Errorf("%w: linked payment account %d has no configured notification channels", ErrInvalidFiatEvidence, accountID)
	}
	if ev.PaymentEventID <= 0 || ev.ApprovalRequestID <= 0 || ev.AccountID != accountID ||
		!(tx.FiatAmount > 0) || strings.TrimSpace(tx.FiatCurrency) == "" || !containsFold(required, ev.Source) {
		return fmt.Errorf("%w: incomplete notification or transaction identity", ErrInvalidFiatEvidence)
	}
	// Changing the account configuration must not silently drop a channel
	// required when the bank evidence was assembled.
	for _, ch := range ev.RequiredChannels {
		if !containsFold(required, ch) {
			return fmt.Errorf("%w: notification channels changed since confirmation", ErrInvalidFiatEvidence)
		}
	}
	// A matched event is not necessarily the event that actually confirmed a
	// channel. Follow the confirmation FK and bind approval to the final event.
	var rows []struct {
		Channel, Provider, Currency, SourceEventID, RawMessageHash string
		EventID, AmountMinor, ApprovalID                           int64
	}
	if err := r.db.WithContext(ctx).Raw(`
        SELECT c.channel::text AS channel, e.id AS event_id, e.provider,
               e.source_event_id, e.raw_message_hash, e.amount_minor, e.currency::text AS currency,
               COALESCE(a.id,0) AS approval_id
        FROM fiat_transaction_confirmations c
        JOIN fiat_payment_events e ON e.id=c.payment_event_id AND e.account_id=c.account_id
          AND e.matched_transaction_id=c.transaction_id AND e.source=c.channel
        LEFT JOIN fiat_payment_confirmation_requests a ON a.transaction_id=c.transaction_id
          AND a.payment_event_id=e.id AND a.decision_status='approved'
        WHERE c.transaction_id=? AND c.account_id=?
          AND e.amount_minor IS NOT NULL AND e.currency IS NOT NULL
    `, tx.ID, accountID).Scan(&rows).Error; err != nil {
		return fmt.Errorf("%w: load confirmed payment events: %v", ErrInvalidFiatEvidence, err)
	}
	for _, ch := range required {
		valid := false
		for _, row := range rows {
			if row.Channel != ch {
				continue
			}
			valid = row.AmountMinor == ev.AmountMinor && strings.EqualFold(row.Currency, strings.TrimSpace(ev.Currency)) &&
				sameFiatProvider(row.Provider, accountProvider)
			if ch == ev.Source {
				valid = valid && row.EventID == ev.PaymentEventID && row.ApprovalID == ev.ApprovalRequestID &&
					(ev.SourceEventID == "" || ev.SourceEventID == row.SourceEventID) &&
					(ev.RawMessageHash == "" || ev.RawMessageHash == strings.TrimSpace(row.RawMessageHash))
			}
			break
		}
		if !valid {
			return fmt.Errorf("%w: missing or inconsistent %s payment confirmation for transaction %d", ErrInvalidFiatEvidence, ch, tx.ID)
		}
	}
	return nil
}

func normalizeFiatProvider(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

func sameFiatProvider(a, b string) bool {
	na, nb := normalizeFiatProvider(a), normalizeFiatProvider(b)
	return na != "" && na == nb
}

func splitNotificationChannels(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" && !containsFold(out, part) {
			out = append(out, part)
		}
	}
	return out
}

func containsFold(items []string, wanted string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), strings.TrimSpace(wanted)) {
			return true
		}
	}
	return false
}
