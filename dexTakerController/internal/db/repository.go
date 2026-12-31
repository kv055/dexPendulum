package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"commons/credentialcrypto"
	"commons/paymentmethods"
	"commons/peach"
	"commons/robosats"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// paymentMethodMatchesLabelSQL is the Postgres predicate for one bound catalog
// label (canonical name or alias_list entry). Keep in sync with
// paymentmethods.CatalogLabelMatches.
const paymentMethodMatchesLabelSQL = `(
	lower(trim(replace(name, '_', ' '))) = lower(trim(replace(?, '_', ' ')))
	OR EXISTS (
		SELECT 1 FROM unnest(alias_list) AS alias_name
		WHERE lower(trim(replace(alias_name, '_', ' '))) = lower(trim(replace(?, '_', ' ')))
	)
)`

// ErrWalletAddressNotFound is the err wallet address not found value.
var ErrWalletAddressNotFound = errors.New("wallet address not found")

// LNDAccountProvider is the lndaccount provider value.
const LNDAccountProvider = "LND wallet"

// TransactionRepository provides database operations for transactions
type TransactionRepository struct {
	limits TradeLimits
	db     *gorm.DB
}

// GetPaymentMethodByName retrieves a payment_methods catalog row by canonical
// name or operator alias. Returns (nil, nil) when the method is not in the catalog.
func (r *TransactionRepository) GetPaymentMethodByName(ctx context.Context, name string) (*PaymentMethod, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	var pm PaymentMethod
	if err := r.db.WithContext(ctx).
		Where(paymentMethodMatchesLabelSQL, name, name).
		First(&pm).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load payment method %s: %w", name, err)
	}
	return &pm, nil
}

// GetChatTemplate returns the active chat request template for a given exchange
// and canonical payment method name. Returns ("", nil) when no template is
// configured so the caller can fall back to the default template.
func (r *TransactionRepository) GetChatTemplate(ctx context.Context, exchange, paymentMethodName string) (string, error) {
	return r.GetChatTemplateForDirection(ctx, exchange, paymentMethodName, "bid")
}

// GetChatTemplateForDirection returns the active chat request template for an
// exchange, payment method, and bid/ask offer direction.
func (r *TransactionRepository) GetChatTemplateForDirection(ctx context.Context, exchange, paymentMethodName, direction string) (string, error) {
	exchange = strings.TrimSpace(exchange)
	paymentMethodName = strings.TrimSpace(paymentMethodName)
	direction = normalizeChatTradeDirection(direction)
	if exchange == "" || paymentMethodName == "" {
		return "", nil
	}
	var template string
	if err := r.db.WithContext(ctx).Raw(`
		SELECT t.template
		FROM payment_method_chat_templates t
		JOIN payment_methods pm ON pm.id = t.payment_method_id
		WHERE t.exchange = ?
		  AND pm.name = ?
		  AND t.trade_direction = ?
		  AND t.is_active
		LIMIT 1
	`, exchange, paymentMethodName, direction).Scan(&template).Error; err != nil {
		return "", fmt.Errorf("load chat template for %s/%s: %w", exchange, paymentMethodName, err)
	}
	return template, nil
}

func normalizeChatTradeDirection(direction string) string {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "ask":
		return "ask"
	default:
		return "bid"
	}
}

// GetChatTemplateVariables resolves the optional account values used by chat
// templates. Bank details are decrypted here and returned as compact,
// deterministic JSON; the encrypted database value is never exposed. currency is
// the trade's fiat currency: a bank transfer without an account in that currency
// is an error, never another currency's IBAN.
func (r *TransactionRepository) GetChatTemplateVariables(ctx context.Context, paymentMethodName, currency string) (map[string]string, error) {
	variables := map[string]string{"email": "", "phone": "", "payment_tag": "", "currency": "", "owner_name": "", "details_encrypted": ""}
	method, err := r.GetPaymentMethodByName(ctx, paymentMethodName)
	if err != nil || method == nil || method.AccountID == nil {
		return variables, err
	}
	account, err := r.GetAccountByID(ctx, *method.AccountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return variables, nil
	}
	variables["email"] = account.Email
	variables["phone"] = account.Phone
	variables["payment_tag"] = account.PaymentTag
	if method.Category != "Bank" {
		return variables, nil
	}
	bank, err := r.GetBankAccountForAccount(ctx, *method.AccountID, currency)
	if err != nil {
		return nil, err
	}
	if bank == nil {
		if currency = strings.TrimSpace(currency); currency != "" {
			return nil, fmt.Errorf("no %s bank account is linked to %s", strings.ToUpper(currency), paymentMethodName)
		}
		return variables, nil
	}
	variables["currency"] = bank.Currency
	if strings.TrimSpace(bank.OwnerName) != "" {
		ownerName, err := credentialcrypto.Decrypt(bank.OwnerName)
		if err != nil {
			return nil, fmt.Errorf("decrypt bank account owner name: %w", err)
		}
		variables["owner_name"] = ownerName
	}
	if strings.TrimSpace(bank.DetailsEncrypted) == "" {
		return variables, nil
	}
	plain, err := credentialcrypto.Decrypt(bank.DetailsEncrypted)
	if err != nil {
		return nil, fmt.Errorf("decrypt bank details: %w", err)
	}
	var details any
	if err := json.Unmarshal([]byte(plain), &details); err != nil {
		return nil, fmt.Errorf("parse bank details: %w", err)
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		return nil, fmt.Errorf("marshal bank details: %w", err)
	}
	variables["details_encrypted"] = string(encoded)
	return variables, nil
}

// PickPaymentMethod returns the linked+active payment method with the highest
// priority among names (name ASC breaks ties). A requested atom matches the
// row's canonical name or any alias_list entry. Returns (nil, nil) when none
// of the names is eligible.
func (r *TransactionRepository) PickPaymentMethod(ctx context.Context, names []string) (*PaymentMethod, error) {
	wanted := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			wanted = append(wanted, name)
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	var pm PaymentMethod
	if err := r.db.WithContext(ctx).
		Where(`is_active AND is_linked AND EXISTS (
			SELECT 1 FROM unnest(?::text[]) AS wanted
			WHERE lower(trim(replace(payment_methods.name, '_', ' '))) = lower(trim(replace(wanted, '_', ' ')))
			   OR EXISTS (
				SELECT 1 FROM unnest(alias_list) AS alias_name
				WHERE lower(trim(replace(alias_name, '_', ' '))) = lower(trim(replace(wanted, '_', ' ')))
			   )
		)`, paymentmethods.TextArray(wanted)).
		Order("priority DESC, name ASC").
		First(&pm).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("pick payment method: %w", err)
	}
	return &pm, nil
}

// GetAccountByID retrieves an accounts row by primary key, decrypting stored
// contact/payment fields (email, phone, payment_tag). Returns (nil, nil) when
// it does not exist (e.g. deleted after a payment method linked it).
func (r *TransactionRepository) GetAccountByID(ctx context.Context, id int64) (*Account, error) {
	var account Account
	if err := r.db.WithContext(ctx).First(&account, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load account %d: %w", id, err)
	}
	for name, field := range map[string]*string{
		"email":       &account.Email,
		"phone":       &account.Phone,
		"payment_tag": &account.PaymentTag,
	} {
		if strings.TrimSpace(*field) == "" {
			continue
		}
		plain, err := credentialcrypto.Decrypt(*field)
		if err != nil {
			return nil, fmt.Errorf("decrypt account %d %s: %w", id, name, err)
		}
		*field = plain
	}
	return &account, nil
}

// GetBankAccountByID retrieves a bank_accounts row by primary key. Returns
// (nil, nil) when it does not exist.
func (r *TransactionRepository) GetBankAccountByID(ctx context.Context, id int64) (*BankAccount, error) {
	var account BankAccount
	if err := r.db.WithContext(ctx).First(&account, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load bank account %d: %w", id, err)
	}
	return &account, nil
}

// GetBankAccountForAccount retrieves one bank_accounts row for a parent
// accounts.id in the given fiat currency (any currency when empty). Prefers
// active rows, then lowest id. Returns (nil, nil) when none exist.
func (r *TransactionRepository) GetBankAccountForAccount(ctx context.Context, accountID int64, currency string) (*BankAccount, error) {
	var account BankAccount
	query := r.db.WithContext(ctx).Where("account_id = ?", accountID)
	if currency = strings.ToUpper(strings.TrimSpace(currency)); currency != "" {
		// Compare as text: the column is an enum on fresh databases and would
		// reject a currency it doesn't list instead of matching nothing.
		query = query.Where("UPPER(CAST(currency AS TEXT)) = ?", currency)
	}
	err := query.Order("is_active DESC, id ASC").
		First(&account).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load bank account for account %d: %w", accountID, err)
	}
	return &account, nil
}

// GetWalletAddressByID retrieves a wallet_addresses row by primary key.
// Returns (nil, nil) when it does not exist.
func (r *TransactionRepository) GetWalletAddressByID(ctx context.Context, id int64) (*WalletAddress, error) {
	var addr WalletAddress
	if err := r.db.WithContext(ctx).First(&addr, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load wallet address %d: %w", id, err)
	}
	return &addr, nil
}

// GetAccountByProvider retrieves an account by provider.
func (r *TransactionRepository) GetAccountByProvider(ctx context.Context, provider string) (*Account, error) {
	var account Account
	if err := r.db.WithContext(ctx).Where("provider = ?", strings.TrimSpace(provider)).First(&account).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("load account %s: %w", provider, err)
	}
	return &account, nil
}

// GetLatestSeedForProvider returns the newest decrypted BIP39 seed stored for
// any account matching provider (case-insensitive), or "" when none exists.
func (r *TransactionRepository) GetLatestSeedForProvider(ctx context.Context, provider string) (string, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return "", nil
	}
	var seedPhrase string
	err := r.db.WithContext(ctx).Raw(`
		SELECT s.seed_phrase
		FROM seeds s
		JOIN accounts a ON a.id = s.account_id
		WHERE lower(a.provider::text) = lower(?)
		ORDER BY s.created_at DESC, s.id DESC
		LIMIT 1
	`, provider).Scan(&seedPhrase).Error
	if err != nil {
		return "", fmt.Errorf("load seed for %s: %w", provider, err)
	}
	if strings.TrimSpace(seedPhrase) == "" {
		return "", nil
	}
	plain, err := credentialcrypto.Decrypt(strings.TrimSpace(seedPhrase))
	if err != nil {
		return "", fmt.Errorf("decrypt seed for %s: %w", provider, err)
	}
	return strings.TrimSpace(plain), nil
}

// GetPeachAccountPayoutInfo resolves the decrypted local receiving account and
// bank-account payout fields for an active, linked catalog payment method so
// Peach can encrypt and hash them for a trade. Bank details are only filled from
// an account in the given fiat currency (any currency when empty).
func (r *TransactionRepository) GetPeachAccountPayoutInfo(ctx context.Context, paymentMethodName, currency string) (*peach.AccountPayoutInfo, error) {
	method, err := r.GetPaymentMethodByName(ctx, paymentMethodName)
	if err != nil {
		return nil, err
	}
	if method == nil || !method.IsActive || method.AccountID == nil {
		return nil, nil
	}
	account, err := r.GetAccountByID(ctx, *method.AccountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, nil
	}
	info := &peach.AccountPayoutInfo{
		Provider:    account.Provider,
		Email:       account.Email,
		Phone:       account.Phone,
		PaymentTag:  account.PaymentTag,
		BankDetails: map[string]string{},
	}
	bank, err := r.GetBankAccountForAccount(ctx, *method.AccountID, currency)
	if err != nil {
		return nil, err
	}
	if bank != nil {
		info.BankCurrency = bank.Currency
		if strings.TrimSpace(bank.OwnerName) != "" {
			owner, err := credentialcrypto.Decrypt(bank.OwnerName)
			if err != nil {
				return nil, fmt.Errorf("decrypt bank account owner name: %w", err)
			}
			info.OwnerName = strings.TrimSpace(owner)
		}
		if strings.TrimSpace(bank.DetailsEncrypted) != "" {
			plain, err := credentialcrypto.Decrypt(bank.DetailsEncrypted)
			if err != nil {
				return nil, fmt.Errorf("decrypt bank details: %w", err)
			}
			var raw map[string]any
			if err := json.Unmarshal([]byte(plain), &raw); err == nil {
				for k, v := range raw {
					if v == nil {
						continue
					}
					info.BankDetails[k] = strings.TrimSpace(fmt.Sprint(v))
				}
			}
		}
	}
	return info, nil
}

// EnsureAccount creates a provider account row if it does not already exist.
func (r *TransactionRepository) EnsureAccount(ctx context.Context, provider string) (*Account, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, errors.New("account provider is required")
	}

	// Guarded insert rather than ON CONFLICT (provider): the accounts table's unique
	// key is (provider, category) since dexUnifiedApi migration 022, and the row's
	// category is left NULL (the only allowed value for e.g. 'LND wallet'), so a
	// provider-only ON CONFLICT has no matching constraint. INSERT ... WHERE NOT EXISTS
	// stays idempotent without depending on a provider-only unique constraint.
	if err := r.db.WithContext(ctx).Exec(`
		INSERT INTO accounts (provider)
		SELECT ?
		WHERE NOT EXISTS (
			SELECT 1 FROM accounts WHERE provider = ?
		)
	`, provider, provider).Error; err != nil {
		return nil, fmt.Errorf("ensure account %s: %w", provider, err)
	}

	return r.GetAccountByProvider(ctx, provider)
}

// GetActiveAPIKeysForProvider retrieves an active apikeys for provider.
func (r *TransactionRepository) GetActiveAPIKeysForProvider(ctx context.Context, provider string) ([]APIKey, error) {
	var keys []APIKey
	if err := r.db.WithContext(ctx).
		Table("api_keys").
		Select("api_keys.*").
		Joins("JOIN accounts ON accounts.id = api_keys.account_id").
		Where("accounts.provider = ? AND accounts.is_active AND api_keys.is_active = TRUE", strings.TrimSpace(provider)).
		Order("api_keys.updated_at DESC, api_keys.id DESC").
		Find(&keys).Error; err != nil {
		return nil, fmt.Errorf("load active API keys for %s: %w", provider, err)
	}
	for i := range keys {
		var err error
		if keys[i].APIKey, err = credentialcrypto.Decrypt(keys[i].APIKey); err != nil {
			return nil, fmt.Errorf("decrypt API key for %s: %w", provider, err)
		}
		if keys[i].APISecret, err = credentialcrypto.Decrypt(keys[i].APISecret); err != nil {
			return nil, fmt.Errorf("decrypt API secret for %s: %w", provider, err)
		}
		if keys[i].Passphrase, err = credentialcrypto.Decrypt(keys[i].Passphrase); err != nil {
			return nil, fmt.Errorf("decrypt API passphrase for %s: %w", provider, err)
		}
	}
	return keys, nil
}

// UpdateAPIKeyPermissions stores the latest normalized permissions for an API key.
func (r *TransactionRepository) UpdateAPIKeyPermissions(ctx context.Context, keyID uint, permissions map[string]string, checkError string, checkedAt time.Time) error {
	if keyID == 0 {
		return errors.New("api key id is required")
	}
	raw, err := json.Marshal(permissions)
	if err != nil {
		return fmt.Errorf("marshal api key permissions: %w", err)
	}
	result := r.db.WithContext(ctx).Exec(`
		UPDATE api_keys
		SET permissions = ?::jsonb,
		    permissions_checked_at = ?,
		    permission_check_error = NULLIF(?, '')
		WHERE id = ?
	`, string(raw), checkedAt, strings.TrimSpace(checkError), keyID)
	if result.Error != nil {
		return fmt.Errorf("update api key permissions for key %d: %w", keyID, result.Error)
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// UpdateAccountHealthCheckedAt updates the timestamp of the latest account health check.
func (r *TransactionRepository) UpdateAccountHealthCheckedAt(ctx context.Context, provider string, healthy bool) (time.Time, error) {
	var checkedAt time.Time
	err := r.db.WithContext(ctx).Raw(`
		UPDATE accounts
		SET last_health_check = CURRENT_TIMESTAMP,
		    is_healthy = ?,
		    updated_at = CURRENT_TIMESTAMP
		WHERE provider = ?
		RETURNING last_health_check
	`, healthy, strings.TrimSpace(provider)).Scan(&checkedAt).Error
	if err != nil {
		return time.Time{}, fmt.Errorf("update account health for %s: %w", provider, err)
	}
	if checkedAt.IsZero() {
		return time.Time{}, gorm.ErrRecordNotFound
	}
	return checkedAt, nil
}

// TransactionFilters represents a transaction filters.
type TransactionFilters struct {
	// Limit is the limit value for the transaction filters.
	Limit int
	// Offset is the offset value for the transaction filters.
	Offset int
	// Status is the current status of the transaction filters.
	Status string
	// Direction is the direction value for the transaction filters.
	Direction string
	// CEX is the cex value for the transaction filters.
	CEX string
	// Dex is the dex value for the transaction filters.
	Dex string
	// IncompleteOnly is the incomplete only value for the transaction filters.
	IncompleteOnly bool
}

// NewTransactionRepository creates a new repository instance
func NewTransactionRepository(db *gorm.DB) *TransactionRepository {
	return &TransactionRepository{db: db}
}

// transactionWrite leaves unset optional fields NULL on insert and preserves
// their stored values on update. Empty provider/refill strings and zero
// required liquidity violate the PostgreSQL enum and CHECK constraints.
func (r *TransactionRepository) transactionWrite(tx *Transaction, omit ...string) *gorm.DB {
	if tx.CexHedgingPosition == "" {
		omit = append(omit, "CexHedgingPosition")
	}
	if tx.BTCPoolRefillStatus == "" {
		omit = append(omit, "BTCPoolRefillStatus")
	}
	if tx.BTCRequiredLiquidity == 0 {
		omit = append(omit, "BTCRequiredLiquidity")
	}
	return r.db.Omit(omit...)
}

// CreateTransaction creates a new transaction record
func (r *TransactionRepository) CreateTransaction(tx *Transaction) error {
	if err := r.assignPrimaryWalletAddress(tx); err != nil {
		return err
	}
	r.maybeResolveOfferDBID(tx)
	if err := r.transactionWrite(tx).Create(tx).Error; err != nil {
		return fmt.Errorf("failed to create transaction: %w", err)
	}
	return nil
}

// maybeResolveOfferDBID best-effort fills DexOfferDBID from the external DexOfferID
// when the FK isn't resolved yet. A missing offers row (or lookup error) leaves the
// FK nil rather than failing the transaction write.
func (r *TransactionRepository) maybeResolveOfferDBID(tx *Transaction) {
	if tx == nil || tx.DexOfferDBID != nil || strings.TrimSpace(tx.DexOfferID) == "" {
		return
	}
	if tx.Dex == DexRoboSats {
		meta, err := ParseDexOfferCreation(tx.DexOfferCreation)
		if err != nil {
			return
		}
		var selected struct {
			CoordinatorID string `json:"venue_coordinator_id"`
		}
		if json.Unmarshal(meta.SelectedOffer, &selected) != nil || selected.CoordinatorID == "" {
			return
		}
		native, err := robosats.NativeOrderID(selected.CoordinatorID, tx.DexOfferID)
		if err != nil {
			return
		}
		// Prefer the namespaced listing. Older rows may already carry a
		// coordinator alongside a bare numeric order.
		listing := selected.CoordinatorID + ":" + native
		var id int64
		result := r.db.Raw(`SELECT id FROM offers WHERE exchange='robosats' AND venue_coordinator_id=? AND offer_id IN (?,?)
            ORDER BY (offer_id=?) DESC LIMIT 1`, selected.CoordinatorID, listing, native, listing).Scan(&id)
		if result.Error == nil && id > 0 {
			tx.DexOfferDBID = &id
		}
		return
	}
	if id, err := r.ResolveOfferDBID(tx.DexOfferID); err == nil {
		tx.DexOfferDBID = id
	}
}

// ResolveOfferDBID returns the offers.id for an external DEX offer_id, or nil when
// no matching offer row exists yet. Best-effort: callers must not fail a trade over
// a missing offers row.
func (r *TransactionRepository) ResolveOfferDBID(offerID string) (*int64, error) {
	offerID = strings.TrimSpace(offerID)
	if offerID == "" {
		return nil, nil
	}
	var ids []int64
	if err := r.db.Table("offers").Where("offer_id = ?", offerID).Limit(1).Pluck("id", &ids).Error; err != nil {
		return nil, fmt.Errorf("resolve offer db id for %s: %w", offerID, err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return &ids[0], nil
}

// GetTransaction retrieves a single transaction by ID
func (r *TransactionRepository) GetTransaction(id uint) (*Transaction, error) {
	var tx Transaction
	if err := r.db.First(&tx, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("transaction not found with ID %d", id)
		}
		return nil, fmt.Errorf("failed to get transaction: %w", err)
	}
	return &tx, nil
}

// GetAllTransactions retrieves all transactions with optional pagination
func (r *TransactionRepository) GetAllTransactions(limit int, offset int) ([]Transaction, error) {
	var transactions []Transaction
	query := r.db.Order("created_at DESC")

	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}

	if err := query.Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get transactions: %w", err)
	}
	return transactions, nil
}

// ListTransactions returns transactions matching the provided filters.
func (r *TransactionRepository) ListTransactions(filters TransactionFilters) ([]Transaction, int64, error) {
	var (
		transactions []Transaction
		total        int64
	)

	query := r.applyTransactionFilters(r.db.Model(&Transaction{}), filters)
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to count transactions: %w", err)
	}

	query = query.Order("created_at DESC")
	if filters.Limit > 0 {
		query = query.Limit(filters.Limit)
	}
	if filters.Offset > 0 {
		query = query.Offset(filters.Offset)
	}

	if err := query.Find(&transactions).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to list transactions: %w", err)
	}

	return transactions, total, nil
}

// GetTransactionsByStatuses returns transactions matching any of the given statuses.
// When direction is non-empty, results are limited to that direction (buy/sell).
func (r *TransactionRepository) GetTransactionsByStatuses(statuses []TransactionStatus, direction string) ([]Transaction, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	var transactions []Transaction
	query := r.db.Where("status IN ?", statuses)
	if dir := strings.TrimSpace(direction); dir != "" {
		query = query.Where("direction = ?", strings.ToLower(dir))
	}
	if err := query.Order("created_at ASC").Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get transactions by statuses: %w", err)
	}
	return transactions, nil
}

// GetDexPendingLiquidity returns the BTC currently reserved by DEX contracts
// that have been taken or have received fiat but have not yet been released.
// The normal GORM model scope excludes soft-deleted transactions.
func (r *TransactionRepository) GetDexPendingLiquidity() (float64, int64, error) {
	var result struct {
		BTCValue         float64 `gorm:"column:btc_value"`
		TransactionCount int64   `gorm:"column:transaction_count"`
	}
	if err := r.db.Model(&Transaction{}).
		Select("COALESCE(SUM(btc_required_liquidity), 0) AS btc_value, COUNT(*) AS transaction_count").
		Where("status IN ?", []TransactionStatus{StatusDexPositionTaken, StatusDexFiatHasArrived}).
		Scan(&result).Error; err != nil {
		return 0, 0, fmt.Errorf("failed to get DEX pending liquidity: %w", err)
	}
	return result.BTCValue, result.TransactionCount, nil
}

// GetActiveHedgelessRefills returns hedgeless cycles whose LND pool has not yet
// been restored. The database's partial unique index limits this to one row, but
// a slice keeps the method tolerant while a migration is being rolled out.
func (r *TransactionRepository) GetActiveHedgelessRefills() ([]Transaction, error) {
	var transactions []Transaction
	if err := r.db.
		Where("trade_mode = ? AND btc_pool_refill_status IS DISTINCT FROM ?", "hedgeless_double_collateral", "restored").
		Order("created_at ASC").
		Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get active hedgeless refills: %w", err)
	}
	return transactions, nil
}

// GetTransactionsByDirection retrieves transactions filtered by direction (buy/sell).
func (r *TransactionRepository) GetTransactionsByDirection(direction string) ([]Transaction, error) {
	var transactions []Transaction
	if err := r.db.Where("direction = ?", strings.ToLower(strings.TrimSpace(direction))).Order("created_at DESC").Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get transactions by direction: %w", err)
	}
	return transactions, nil
}

func (r *TransactionRepository) applyTransactionFilters(query *gorm.DB, filters TransactionFilters) *gorm.DB {
	if filters.IncompleteOnly {
		query = query.Where("transaction_complete = ?", false)
	}
	if status := strings.TrimSpace(filters.Status); status != "" {
		query = query.Where("status = ?", status)
	}
	if direction := strings.TrimSpace(filters.Direction); direction != "" {
		query = query.Where("direction = ?", strings.ToLower(direction))
	}
	if cex := strings.TrimSpace(filters.CEX); cex != "" {
		query = query.Where("cex = ?", cex)
	}
	if dex := strings.TrimSpace(filters.Dex); dex != "" {
		query = query.Where("dex = ?", dex)
	}
	return query
}

// GetTransactionsByCEX retrieves transactions filtered by CEX name
func (r *TransactionRepository) GetTransactionsByCEX(cexName string) ([]Transaction, error) {
	var transactions []Transaction
	if err := r.db.Where("cex = ?", cexName).Order("created_at DESC").Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get transactions by CEX: %w", err)
	}
	return transactions, nil
}

var ErrStaleTransaction = errors.New("transaction changed since it was read")

// UpdateTransaction compares the loaded version at the write boundary. A
// worker may hold an advisory lock while an independent fiat writer commits.
// Never upsert a missing row or replay a stale snapshot over that commit.
func (r *TransactionRepository) UpdateTransaction(tx *Transaction) error {
	if tx.ID == 0 {
		return errors.New("transaction ID is required for update")
	}
	r.maybeResolveOfferDBID(tx)
	previous := tx.UpdatedAt.Truncate(time.Microsecond)
	next := time.Now().UTC().Truncate(time.Microsecond)
	if !next.After(previous) {
		next = previous.Add(time.Microsecond)
	}
	write := *tx
	write.UpdatedAt = next
	// Only the fiat confirmation writers can change the evidence. A completed
	// trade can still have an outstanding refill, but cannot be reopened here.
	query := r.transactionWrite(&write, "ID", "CreatedAt", "DexFiatArrival").Model(&Transaction{}).
		Where("id = ? AND updated_at = ?", tx.ID, previous)
	if !write.TransactionComplete {
		query = query.Where("transaction_complete = false")
	}
	result := query.Select("*").UpdateColumns(&write)
	if result.Error != nil {
		return fmt.Errorf("failed to update transaction: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("%w: %d", ErrStaleTransaction, tx.ID)
	}
	tx.UpdatedAt = next
	return nil
}

// DeleteTransaction deletes a transaction (soft delete)
func (r *TransactionRepository) DeleteTransaction(id uint) error {
	if err := r.db.Delete(&Transaction{}, id).Error; err != nil {
		return fmt.Errorf("failed to delete transaction: %w", err)
	}
	return nil
}

// GetIncompleteTransactions retrieves transactions that still require automated
// or operator lifecycle work.
func (r *TransactionRepository) GetIncompleteTransactions() ([]Transaction, error) {
	var transactions []Transaction
	if err := r.db.Where("transaction_complete = ?", false).Order("created_at ASC").Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get incomplete transactions: %w", err)
	}
	return transactions, nil
}

// ListReleasePendingTransactionIDs returns the ids of rows whose fiat has
// arrived and need BTC release, plus released hedgeless rows whose post-release
// security-deposit return has not yet been initiated (e.g. after a crash
// between release persistence and deposit return). Rows parked for review carry
// a *NeedsReview status and are excluded.
func (r *TransactionRepository) ListReleasePendingTransactionIDs(ctx context.Context) ([]uint, error) {
	var ids []uint
	if err := r.db.WithContext(ctx).Model(&Transaction{}).
		Where(
			`transaction_complete = ? AND (
				status = ?
				OR (
					status = ?
					AND trade_mode = ?
					AND CASE WHEN dex_offer_creation->'bisq_execution' IS NOT NULL
                         THEN (dex_offer_creation->'bisq_execution'->>'security_deposit_sats')::numeric > 0
                         ELSE btc_required_liquidity > cex_bitcoin_amount END
                    AND COALESCE(btc_pool_refill_status, '') <> ?
					AND COALESCE(btc_pool_refill_details->'security_deposit_return'->>'status', '') NOT IN ?
				)
			)`,
			false,
			StatusDexFiatHasArrived,
			StatusDexPositionReleased,
			"hedgeless_double_collateral",
			"restored",
			[]string{"initiated", "returned", "needs_review"},
		).
		Order("created_at ASC").
		Pluck("id", &ids).Error; err != nil {
		return nil, fmt.Errorf("failed to list release-pending transactions: %w", err)
	}
	return ids, nil
}

// GetTransactionsForHealthcheck returns every row that still requires automated
// or operator lifecycle work, including released-but-unverified rows.
func (r *TransactionRepository) GetTransactionsForHealthcheck() ([]Transaction, error) {
	var transactions []Transaction
	if err := r.db.
		Where("transaction_complete = ?", false).
		Order("created_at ASC").
		Find(&transactions).Error; err != nil {
		return nil, fmt.Errorf("failed to get transactions for healthcheck: %w", err)
	}
	return transactions, nil
}

// GetTransactionCount returns the total number of transactions
func (r *TransactionRepository) GetTransactionCount() (int64, error) {
	var count int64
	if err := r.db.Model(&Transaction{}).Count(&count).Error; err != nil {
		return 0, fmt.Errorf("failed to count transactions: %w", err)
	}
	return count, nil
}

// GetPnlStats returns PnL statistics
func (r *TransactionRepository) GetPnlStats() (map[string]interface{}, error) {
	var stats struct {
		TotalPnl float64
		AvgPnl   float64
		MaxPnl   float64
		MinPnl   float64
		TxCount  int64
	}

	if err := r.db.Model(&Transaction{}).
		Where(validSettlementSQL).
		Select(
			"COALESCE(SUM(total_transaction_pnl), 0) as total_pnl",
			"COALESCE(AVG(total_transaction_pnl), 0) as avg_pnl",
			"COALESCE(MAX(total_transaction_pnl), 0) as max_pnl",
			"COALESCE(MIN(total_transaction_pnl), 0) as min_pnl",
			"COUNT(*) as tx_count",
		).
		Scan(&stats).Error; err != nil {
		return nil, fmt.Errorf("failed to get PnL stats: %w", err)
	}

	if stats.TxCount == 0 {
		return map[string]interface{}{"tx_count": int64(0)}, nil
	}
	return map[string]interface{}{
		"total_pnl": stats.TotalPnl,
		"avg_pnl":   stats.AvgPnl,
		"max_pnl":   stats.MaxPnl,
		"min_pnl":   stats.MinPnl,
		"tx_count":  stats.TxCount,
	}, nil
}

// CountTransactionsByStatus returns the number of transactions per lifecycle status.
func (r *TransactionRepository) CountTransactionsByStatus() (map[string]int64, error) {
	var rows []struct {
		Status string
		Count  int64
	}
	if err := r.db.Model(&Transaction{}).
		Select("status, COUNT(*) as count").
		Group("status").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to count transactions by status: %w", err)
	}
	out := make(map[string]int64, len(rows))
	for _, row := range rows {
		out[row.Status] = row.Count
	}
	return out, nil
}

// GetWalletAddressByLabel retrieves a wallet address by label.
func (r *TransactionRepository) GetWalletAddressByLabel(label string) (*WalletAddress, error) {
	var wallet WalletAddress
	if err := r.db.Where("label = ?", label).First(&wallet).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w for label %q", ErrWalletAddressNotFound, label)
		}
		return nil, fmt.Errorf("failed to get wallet address by label %q: %w", label, err)
	}
	return &wallet, nil
}

// SaveWalletAddress stores or updates a wallet address record.
func (r *TransactionRepository) SaveWalletAddress(wallet *WalletAddress) error {
	if wallet == nil {
		return errors.New("wallet address is required")
	}
	if wallet.Label == "" {
		return errors.New("wallet label is required")
	}
	if wallet.Address == "" {
		return errors.New("wallet address value is required")
	}

	if err := r.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "label"}},
		DoUpdates: clause.AssignmentColumns([]string{"address", "updated_at"}),
	}).Create(wallet).Error; err != nil {
		return fmt.Errorf("failed to save wallet address %q: %w", wallet.Label, err)
	}
	return nil
}

// GetPrimaryWalletAddress retrieves a primary wallet address.
func (r *TransactionRepository) GetPrimaryWalletAddress() (*WalletAddress, error) {
	return r.GetWalletAddressByLabel("Primary")
}

// GetWithdrawalBeneficiary returns the operator's legal name and country from
// the highest-priority active bank account. The owner name is decrypted only at
// this execution boundary and is never copied into deployment configuration.
func (r *TransactionRepository) GetWithdrawalBeneficiary(ctx context.Context) (string, string, error) {
	var row struct {
		OwnerName string
		Country   string
	}
	result := r.db.WithContext(ctx).Raw(`
		SELECT ba.owner_name, COALESCE(ba.country, '') AS country
		FROM bank_accounts ba
		JOIN accounts a ON a.id = ba.account_id
		WHERE ba.is_active AND a.is_active AND a.category = 'Bank'
		ORDER BY a.payment_priority ASC NULLS LAST, ba.id ASC
		LIMIT 1
	`).Scan(&row)
	if result.Error != nil {
		return "", "", fmt.Errorf("load withdrawal beneficiary: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", "", fmt.Errorf("no active bank account is configured for the withdrawal beneficiary")
	}
	name, err := credentialcrypto.Decrypt(strings.TrimSpace(row.OwnerName))
	if err != nil {
		return "", "", fmt.Errorf("decrypt withdrawal beneficiary name: %w", err)
	}
	name = strings.TrimSpace(name)
	country := strings.ToUpper(strings.TrimSpace(row.Country))
	if name == "" || len(country) != 2 {
		return "", "", fmt.Errorf("active bank account must have an owner name and ISO alpha-2 country for Coinbase withdrawals")
	}
	return name, country, nil
}

// ListWalletAddresses returns all stored wallet address records.
func (r *TransactionRepository) ListWalletAddresses() ([]WalletAddress, error) {
	var wallets []WalletAddress
	if err := r.db.Order("created_at ASC, id ASC").Find(&wallets).Error; err != nil {
		return nil, fmt.Errorf("failed to list wallet addresses: %w", err)
	}
	return wallets, nil
}

// UpdateAccountHealth records the latest health state for a provider.
func (r *TransactionRepository) UpdateAccountHealth(ctx context.Context, provider string, healthy bool) error {
	_, err := r.UpdateAccountHealthCheckedAt(ctx, provider, healthy)
	return err
}

func (r *TransactionRepository) assignPrimaryWalletAddress(tx *Transaction) error {
	if tx == nil || tx.HubAddress != "" {
		return nil
	}

	primary, err := r.GetPrimaryWalletAddress()
	if err != nil {
		if errors.Is(err, ErrWalletAddressNotFound) || primary == nil {
			return nil
		}
		return fmt.Errorf("failed to assign primary wallet address: %w", err)
	}

	tx.HubAddress = primary.Address
	return nil
}

// FlagTransactionForReview records an operator-facing review reason on a row
// without changing its lifecycle status, so the workers that own the row
// (fiat matching, release, release verification) keep running. It applies only
// while the row is still in expected status and leaves updated_at untouched, so
// age-based checks are not reset. Reports whether a row was updated.
func (r *TransactionRepository) FlagTransactionForReview(ctx context.Context, id uint, expected TransactionStatus, reason string) (bool, error) {
	if id == 0 {
		return false, errors.New("transaction ID is required for review flag")
	}
	res := r.db.WithContext(ctx).Model(&Transaction{}).
		Where("id = ? AND status = ?", id, expected).
		UpdateColumn("status_reason", reason)
	if res.Error != nil {
		return false, fmt.Errorf("flag transaction %d for review: %w", id, res.Error)
	}
	return res.RowsAffected == 1, nil
}
