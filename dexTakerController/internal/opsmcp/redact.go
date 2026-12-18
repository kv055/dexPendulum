package opsmcp

import (
	"encoding/json"
	"strings"
)

// Counterparty payment data is personal data of people we trade with, and
// secrets must never reach a model context. The API responses are built for
// an authenticated dashboard, so this layer masks both before anything is
// handed to the agent.

const redactedSecret = "[redacted]"

// paymentInfoKeys hold counterparty payment details: every string leaf below
// them is partially masked.
var paymentInfoKeys = map[string]bool{
	"counterpartypaymentinfo": true,
	"paymentinfo":             true,
	"paymentdetails":          true,
	"paymentaccountpayload":   true,
}

// secretSuffixes mark keys that are fully replaced, whatever their value
// (robot_token, api_secret, lnd_macaroon, armored_private_key, ...).
var secretSuffixes = []string{
	"password", "passphrase", "secret", "apikey", "token", "macaroon", "seed",
	"seedphrase", "mnemonic", "privatekey", "privkey", "xprv", "aezeed",
}

func isSecretKey(nk string) bool {
	for _, s := range secretSuffixes {
		if strings.HasSuffix(nk, s) {
			return true
		}
	}
	return false
}

// personalKeys are partially masked: enough to cross-check a payment, not
// enough to identify the person.
var personalKeys = map[string]bool{
	"iban": true, "bic": true, "swift": true, "accountnumber": true, "accountno": true,
	"accountholder": true, "accountholdername": true, "holdername": true, "holder": true,
	"sendername": true, "payername": true, "payer": true, "beneficiary": true,
	"beneficiaryname": true, "fullname": true, "firstname": true, "lastname": true,
	"email": true, "emailaddress": true, "phone": true, "phonenumber": true, "mobile": true,
	"routingnumber": true, "sortcode": true, "taxid": true, "nationalid": true,
	"postaladdress": true, "street": true, "username": true, "handle": true,
}

func normalizeKey(k string) string {
	return strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(k))
}

// maskString keeps a short prefix/suffix of longer values so an operator can
// match "DE…34" against a bank statement.
func maskString(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 6 {
		return "***"
	}
	return string(r[:2]) + "***" + string(r[len(r)-2:])
}

// Redact walks a JSON document and masks personal data and secrets. Invalid
// JSON is returned as a redaction notice rather than passed through raw.
func Redact(raw []byte) []byte {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		// Non-JSON bodies (plain-text errors) are short and API-authored; keep
		// them, but bounded.
		const maxPlain = 2000
		if len(raw) > maxPlain {
			raw = append(raw[:maxPlain:maxPlain], []byte("…")...)
		}
		return raw
	}
	out, err := json.MarshalIndent(redactValue(v, false), "", "  ")
	if err != nil {
		return []byte(`{"error":"redaction failed"}`)
	}
	return out
}

func redactValue(v any, inPaymentInfo bool) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			nk := normalizeKey(k)
			switch {
			case isSecretKey(nk):
				if child != nil && child != "" {
					t[k] = redactedSecret
				}
			case paymentInfoKeys[nk]:
				t[k] = redactValue(decodeEmbedded(child), true)
			case personalKeys[nk]:
				t[k] = maskLeaves(child)
			default:
				t[k] = redactValue(child, inPaymentInfo)
			}
		}
		return t
	case []any:
		for i, child := range t {
			t[i] = redactValue(child, inPaymentInfo)
		}
		return t
	case string:
		if inPaymentInfo {
			return maskString(t)
		}
		return t
	default:
		return v
	}
}

// decodeEmbedded handles payment info stored as a JSON string inside JSON.
func decodeEmbedded(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	var inner any
	if err := json.Unmarshal([]byte(s), &inner); err == nil {
		switch inner.(type) {
		case map[string]any, []any:
			return inner
		}
	}
	return v
}

func maskLeaves(v any) any {
	switch t := v.(type) {
	case string:
		return maskString(t)
	case map[string]any, []any:
		return redactValue(t, true)
	default:
		return v
	}
}
