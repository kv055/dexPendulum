package peach

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PaymentData holds a user's payout details for one Peach payment method.
// Keys match Peach's PaymentDataInfoFields (e.g. "iban", "bic", "beneficiary",
// "userName", "email", "phone", "reference", "ukBankAccount", "ukSortCode").
type PaymentData map[string]string

// PaymentDataInfoFields lists the canonical Peach payment data field names in
// the exact order defined by peach-app's PaymentDataInfoFields.
var PaymentDataInfoFields = []string{
	"accountNumber",
	"accountType",
	"alias",
	"aliasType",
	"bankAccountNumber",
	"bankBranch",
	"bankCode",
	"bankName",
	"beneficiary",
	"beneficiaryAddress",
	"bic",
	"branchCode",
	"branchName",
	"bsbNumber",
	"cedulaID",
	"DNI",
	"email",
	"iban",
	"lnurlAddress",
	"mobileMoneyIdentifier",
	"name",
	"nameTag",
	"phone",
	"pixAlias",
	"postePayNumber",
	"receiveAddress",
	"receiveAddressEthereum",
	"receiveAddressSolana",
	"receiveAddressTron",
	"reference",
	"residentialAddress",
	"routingDetails",
	"RUT",
	"steamFriendCode",
	"ukBankAccount",
	"ukSortCode",
	"userId",
	"userName",
	"wallet",
	"mpesa_name",
	"mpesa_phone",
	"mpesa_finalCurrency",
}

// doNotHash matches peach-app's hashPaymentData.ts doNotHash list.
var doNotHashFields = map[string]bool{
	"beneficiary":         true,
	"bic":                 true,
	"name":                true,
	"reference":           true,
	"ukSortCode":          true,
	"mpesa_name":          true,
	"residentialAddress":  true,
	"mpesa_finalCurrency": true,
}

// NormalizeIBAN strips whitespace and uppercases an IBAN, matching peach-app.
func NormalizeIBAN(iban string) string {
	var b strings.Builder
	for _, r := range iban {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '-' {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}

// CleanPaymentData extracts only recognized Peach payment data info fields with
// non-empty values and applies field normalization (IBAN whitespace stripping).
func CleanPaymentData(data PaymentData) PaymentData {
	out := make(PaymentData)
	for _, field := range PaymentDataInfoFields {
		val := strings.TrimSpace(data[field])
		if val == "" {
			continue
		}
		if field == "iban" {
			val = NormalizeIBAN(val)
		}
		out[field] = val
	}
	return out
}

// HashPaymentData returns Peach's SHA-256 hashes of all hashable payment data
// fields (lowercased before hashing), matching hashPaymentData.ts.
func HashPaymentData(data PaymentData) []string {
	cleaned := CleanPaymentData(data)
	hashes := make([]string, 0, len(cleaned))
	for _, field := range PaymentDataInfoFields {
		if doNotHashFields[field] {
			continue
		}
		val, ok := cleaned[field]
		if !ok || val == "" {
			continue
		}
		sum := sha256.Sum256([]byte(strings.ToLower(val)))
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	return hashes
}

// BuildOfferPaymentData constructs the OfferPaymentData map expected by Peach's
// offer and trade request endpoints for one payment method.
func BuildOfferPaymentData(peachMethod string, data PaymentData, country string) OfferPaymentData {
	entry := OfferPaymentDataEntry{
		Hashes:  HashPaymentData(data),
		Country: strings.TrimSpace(country),
	}
	return OfferPaymentData{
		peachMethod: entry,
	}
}

// EncryptedPaymentBundle holds the encrypted payment data, symmetric key, and
// signatures required by performInstantTrade and performBuyOfferTradeRequest.
type EncryptedPaymentBundle struct {
	SymmetricKey          string
	SymmetricKeyEncrypted string
	SymmetricKeySignature string
	PaymentDataEncrypted  string
	PaymentDataSignature  string
	PaymentDataHashed     OfferPaymentData
}

// EncryptPaymentDataForTrade generates a fresh 32-byte random symmetric key,
// encrypts & signs it to all proven PGP keys of both traders, and symmetrically
// encrypts & signs the cleaned payment data JSON.
func (id *Identity) EncryptPaymentDataForTrade(
	peachMethod string,
	data PaymentData,
	country string,
	selfUser PublicUser,
	counterparty PublicUser,
) (*EncryptedPaymentBundle, error) {
	selfKeys := UserProvenPGPPublicKeys(selfUser)
	if len(selfKeys) == 0 {
		// Fall back to our local identity public key if selfUser wasn't hydrated with proofs yet.
		selfKeys = []string{id.PGPPublicKey()}
	}
	otherKeys := UserProvenPGPPublicKeys(counterparty)
	if len(otherKeys) == 0 {
		return nil, errors.New("peach: counterparty has no proven PGP public key")
	}
	recipients := append(append([]string(nil), selfKeys...), otherKeys...)

	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		return nil, fmt.Errorf("peach: random symmetric key: %w", err)
	}
	symKey := hex.EncodeToString(rawKey)

	symEnc, symSig, err := id.SignAndEncrypt(symKey, recipients)
	if err != nil {
		return nil, fmt.Errorf("peach: encrypt symmetric key: %w", err)
	}

	cleaned := CleanPaymentData(data)
	jsonBytes, err := json.Marshal(cleaned)
	if err != nil {
		return nil, fmt.Errorf("peach: marshal payment data: %w", err)
	}
	pdEnc, pdSig, err := id.SignAndEncryptSymmetric(string(jsonBytes), symKey)
	if err != nil {
		return nil, fmt.Errorf("peach: encrypt payment data: %w", err)
	}

	return &EncryptedPaymentBundle{
		SymmetricKey:          symKey,
		SymmetricKeyEncrypted: symEnc,
		SymmetricKeySignature: symSig,
		PaymentDataEncrypted:  pdEnc,
		PaymentDataSignature:  pdSig,
		PaymentDataHashed:     BuildOfferPaymentData(peachMethod, cleaned, country),
	}, nil
}

// AccountPayoutInfo carries the decrypted local account and bank-account fields
// from dexArbTrading's accounts + bank_accounts tables so they can be mapped to
// Peach's PaymentData schema without duplicating payout details.
type AccountPayoutInfo struct {
	Provider      string
	Email         string
	Phone         string
	PaymentTag    string
	OwnerName     string
	BankCountry   string
	BankCurrency  string
	BankDetails   map[string]string
}

// CatalogMethodToPeachMethods returns the ordered Peach payment method IDs that
// correspond to a dexArbTrading canonical payment method name.
func CatalogMethodToPeachMethods(catalogMethod string) []string {
	norm := strings.ToLower(strings.TrimSpace(catalogMethod))
	norm = strings.ReplaceAll(norm, "_", " ")
	norm = strings.Join(strings.Fields(norm), " ")

	switch norm {
	case "sepa instant", "instant sepa", "sepa instant transfer":
		return []string{"instantSepa", "sepa"}
	case "sepa", "sepa transfer", "sepa bank transfer":
		return []string{"sepa", "instantSepa"}
	case "revolut":
		return []string{"revolut"}
	case "wise", "transferwise":
		return []string{"wise"}
	case "paypal":
		return []string{"paypal"}
	case "n26":
		return []string{"n26"}
	case "strike":
		return []string{"strike"}
	case "bizum":
		return []string{"bizum"}
	case "twint":
		return []string{"twint"}
	case "faster payments", "uk faster payments":
		return []string{"fasterPayments"}
	case "mb way", "mbway":
		return []string{"mbWay"}
	case "satispay":
		return []string{"satispay"}
	case "blik":
		return []string{"blik"}
	case "swish":
		return []string{"swish"}
	case "vipps":
		return []string{"vipps"}
	case "mobilepay":
		return []string{"mobilePay"}
	case "paysera":
		return []string{"paysera"}
	case "skrill":
		return []string{"skrill"}
	case "neteller":
		return []string{"neteller"}
	case "advcash":
		return []string{"advcash"}
	case "interac", "interac e-transfer":
		return []string{"interac"}
	case "iris":
		return []string{"iris"}
	case "keks pay", "kekspay":
		return []string{"keksPay"}
	case "lydia":
		return []string{"lydia"}
	case "wero":
		return []string{"wero"}
	case "poste pay", "postepay":
		return []string{"postePay"}
	case "friends24":
		return []string{"friends24"}
	case "bankera":
		return []string{"bankera"}
	case "icard":
		return []string{"icard"}
	case "national transfer":
		return []string{"nationalTransfer"}
	default:
		// Allow direct Peach method IDs (e.g. "instantSepa", "revolut") as fallback.
		if trimmed := strings.TrimSpace(catalogMethod); trimmed != "" {
			return []string{trimmed}
		}
		return nil
	}
}

// MatchOfferPaymentMethod picks the best Peach payment method ID accepted by an
// offer for the requested currency and canonical catalog payment method.
func MatchOfferPaymentMethod(catalogMethod, currency string, meansOfPayment map[string][]string) (string, error) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	offered := meansOfPayment[cur]
	if len(offered) == 0 {
		return "", fmt.Errorf("peach: offer does not accept currency %s", cur)
	}
	candidates := CatalogMethodToPeachMethods(catalogMethod)
	for _, want := range candidates {
		for _, have := range offered {
			if strings.EqualFold(want, have) {
				return have, nil
			}
			// Match nationalTransfer<CC> when catalog method is "National Transfer".
			if strings.EqualFold(want, "nationalTransfer") && strings.HasPrefix(strings.ToLower(have), "nationaltransfer") {
				return have, nil
			}
		}
	}
	return "", fmt.Errorf("peach: offer does not accept %q in %s (offered: %s)", catalogMethod, cur, strings.Join(offered, ", "))
}

// BuildPaymentDataFromAccount converts local account & bank details into a
// validated Peach PaymentData map for peachMethod. It returns an actionable
// error when required payout fields are missing.
func BuildPaymentDataFromAccount(peachMethod string, acct AccountPayoutInfo) (PaymentData, error) {
	method := strings.TrimSpace(peachMethod)
	if method == "" {
		return nil, errors.New("peach: payment method is required")
	}
	data := make(PaymentData)
	detail := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(acct.BankDetails[k]); v != "" {
				return v
			}
		}
		return ""
	}
	owner := strings.TrimSpace(acct.OwnerName)
	iban := NormalizeIBAN(detail("iban", "IBAN"))
	bic := strings.TrimSpace(detail("bic", "BIC", "swift"))
	email := strings.TrimSpace(acct.Email)
	phone := strings.TrimSpace(acct.Phone)
	tag := strings.TrimSpace(acct.PaymentTag)

	switch strings.ToLower(method) {
	case "sepa", "instantsepa":
		if iban == "" {
			return nil, fmt.Errorf("add an IBAN on the linked bank account to trade %s on Peach", method)
		}
		if owner == "" {
			return nil, fmt.Errorf("add an account holder name (beneficiary) on the linked bank account to trade %s on Peach", method)
		}
		data["iban"] = iban
		data["beneficiary"] = owner
		if bic != "" {
			data["bic"] = bic
		}
		return CleanPaymentData(data), nil

	case "revolut":
		if tag == "" && phone == "" && email == "" {
			return nil, errors.New("add a Revolut tag, phone number, or email on the linked Revolut account to trade on Peach")
		}
		if tag != "" {
			if !strings.HasPrefix(tag, "@") {
				tag = "@" + tag
			}
			data["userName"] = tag
		}
		if phone != "" {
			data["phone"] = phone
		}
		if email != "" {
			data["email"] = email
		}
		if owner != "" {
			data["beneficiary"] = owner
		}
		return CleanPaymentData(data), nil

	case "wise":
		if email == "" && tag == "" && iban == "" {
			return nil, errors.New("add an email, Wisetag, or IBAN on the linked Wise account to trade on Peach")
		}
		if email != "" {
			data["email"] = email
		}
		if tag != "" {
			data["userName"] = tag
		}
		if iban != "" {
			data["iban"] = iban
		}
		if owner != "" {
			data["beneficiary"] = owner
		}
		return CleanPaymentData(data), nil

	case "paypal":
		if email == "" && tag == "" {
			return nil, errors.New("add an email or PayPal.Me handle on the linked PayPal account to trade on Peach")
		}
		if tag != "" {
			data["userName"] = tag
		}
		if email != "" {
			data["email"] = email
		}
		return CleanPaymentData(data), nil

	case "n26":
		if email == "" && phone == "" && iban == "" {
			return nil, errors.New("add an email, phone, or IBAN on the linked N26 account to trade on Peach")
		}
		if email != "" {
			data["email"] = email
		}
		if phone != "" {
			data["phone"] = phone
		}
		if iban != "" {
			data["iban"] = iban
		}
		if owner != "" {
			data["beneficiary"] = owner
		}
		return CleanPaymentData(data), nil

	case "fasterpayments":
		accNum := detail("account_number", "ukBankAccount", "accountNumber")
		sortCode := detail("sort_code", "ukSortCode", "sortCode")
		if accNum == "" || sortCode == "" || owner == "" {
			return nil, errors.New("add account holder name, UK account number, and sort code on the linked bank account to trade Faster Payments on Peach")
		}
		data["beneficiary"] = owner
		data["ukBankAccount"] = accNum
		data["ukSortCode"] = sortCode
		return CleanPaymentData(data), nil

	case "bizum", "twint", "mbway", "satispay", "swish", "vipps", "mobilepay", "blik", "lydia", "wero", "kekspay", "iris":
		if phone == "" {
			return nil, fmt.Errorf("add a phone number on the linked account to trade %s on Peach", method)
		}
		data["phone"] = phone
		if owner != "" {
			data["beneficiary"] = owner
		}
		return CleanPaymentData(data), nil

	case "strike":
		if tag == "" && email == "" {
			return nil, errors.New("add a Strike username or email on the linked account to trade on Peach")
		}
		if tag != "" {
			data["userName"] = tag
		}
		if email != "" {
			data["email"] = email
		}
		return CleanPaymentData(data), nil

	case "paysera", "skrill", "neteller", "advcash", "interac", "bankera", "icard":
		if email == "" && iban == "" && tag == "" {
			return nil, fmt.Errorf("add an email, handle, or IBAN on the linked account to trade %s on Peach", method)
		}
		if email != "" {
			data["email"] = email
		}
		if iban != "" {
			data["iban"] = iban
		}
		if tag != "" {
			data["userName"] = tag
		}
		if owner != "" {
			data["beneficiary"] = owner
		}
		return CleanPaymentData(data), nil

	default:
		// Generic nationalTransfer<CC> or other bank/electronic rails.
		if iban != "" {
			data["iban"] = iban
		}
		if acc := detail("account_number", "accountNumber"); acc != "" {
			data["accountNumber"] = acc
		}
		if bic != "" {
			data["bic"] = bic
		}
		if owner != "" {
			data["beneficiary"] = owner
		}
		if email != "" {
			data["email"] = email
		}
		if phone != "" {
			data["phone"] = phone
		}
		if tag != "" {
			data["userName"] = tag
		}
		cleaned := CleanPaymentData(data)
		if len(HashPaymentData(cleaned)) == 0 {
			return nil, fmt.Errorf("linked account has no hashable payout details (IBAN, email, phone, or handle) for %s on Peach", method)
		}
		return cleaned, nil
	}
}
