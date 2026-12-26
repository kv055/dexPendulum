package pushpush

import (
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
)

// amountRe matches a fiat amount with optional leading/trailing currency symbol
// or ISO code, supporting both US ("$1,234.56") and European ("€1.234,56",
// "100,00 €") number formats.
var (
	amountRe   = regexp.MustCompile(`(?i)(?:(USD|EUR|GBP|AUD|CHF|SEK|NOK|CAD)\s+|[\$€£]\s?)?\d[\d.,]*(?:\s?(?:USD|EUR|GBP|AUD|CHF|SEK|NOK|CAD|[\$€£]))?`)
	nameRe     = regexp.MustCompile(`\b([A-Z][a-z]+(\s[A-Z][a-z]+)+)\b`) // "Jane Doe"
	multiSpace = regexp.MustCompile(`\s+`)
)

// currencySymbol maps a detected currency symbol to its ISO code.
var currencySymbol = map[string]string{
	"$": "USD", "€": "EUR", "£": "GBP",
}

// currencyWord maps a currency ISO code to its canonical uppercase code.
var currencyWord = map[string]string{
	"usd": "USD", "eur": "EUR", "gbp": "GBP",
	"aud": "AUD", "chf": "CHF", "sek": "SEK", "nok": "NOK", "cad": "CAD",
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// parseLocaleDecimal parses US ("1,234.56"), European ("1.234,56", "1,00"),
// and 1-decimal ("10.5", "10,5") numeric strings into an exact decimal without
// floating-point rounding drift or misinterpreting comma decimals as thousands
// separators.
func parseLocaleDecimal(raw string) (decimal.Decimal, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, ".,")
	if raw == "" {
		return decimal.Zero, false
	}
	lastComma := strings.LastIndex(raw, ",")
	lastDot := strings.LastIndex(raw, ".")
	sepAt := lastComma
	if lastDot > sepAt {
		sepAt = lastDot
	}
	normalized := raw
	if sepAt >= 0 {
		frac := raw[sepAt+1:]
		sepChar := raw[sepAt]
		otherCount := strings.Count(raw[:sepAt], string(sepChar))
		// Treat the rightmost separator as a decimal separator when it has 1-2
		// fractional digits and isn't repeated earlier as a grouping separator.
		if (len(frac) == 1 || len(frac) == 2) && otherCount == 0 {
			whole := strings.NewReplacer(",", "", ".", "").Replace(raw[:sepAt])
			normalized = whole + "." + frac
		} else {
			normalized = strings.NewReplacer(",", "", ".", "").Replace(raw)
		}
	}
	v, err := decimal.NewFromString(normalized)
	if err != nil {
		return decimal.Zero, false
	}
	return v, true
}

// parseAmountDecimal extracts an exact decimal amount and uppercased currency
// code from text, returning (decimal.Zero, "") when no amount is found.
//
// It scans all candidate matches and prefers one carrying a currency symbol or
// ISO code (e.g. "€1,00", "100.00 EUR", "100,00 €"). Digit runs glued to a
// preceding letter ("N26", "IBAN123") and non-USD prefixed dollar signs
// ("MX$100", "AR$100", "COP$100") are skipped.
func parseAmountDecimal(text string) (decimal.Decimal, string) {
	matches := amountRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return decimal.Zero, ""
	}

	type cand struct {
		amount   decimal.Decimal
		currency string
	}

	var best *cand
	var fallback *cand
	for _, loc := range matches {
		match := strings.TrimSpace(text[loc[0]:loc[1]])
		if match == "" {
			continue
		}
		// Reject digit runs immediately preceded by a letter (e.g. "N26", "IBAN123")
		// and prefixed foreign dollar symbols (e.g. "MX$100", "AR$100", "CA$100").
		startIdx := loc[0]
		for startIdx < loc[1] && text[startIdx] == ' ' {
			startIdx++
		}
		if startIdx > 0 && isASCIILetter(text[startIdx-1]) {
			continue
		}
		di := startIdx
		for di < loc[1] && (text[di] < '0' || text[di] > '9') {
			di++
		}
		if di > 0 && di > startIdx && isASCIILetter(text[di-1]) {
			// Allow leading ISO code separated by whitespace (e.g. "EUR 100"),
			// but reject glued letter+digit like "N26".
			if text[di-1] != ' ' {
				continue
			}
		}

		currency := ""
		numPart := match
		// Check leading currency symbol.
		for sym, code := range currencySymbol {
			if strings.HasPrefix(numPart, sym) {
				currency = code
				numPart = strings.TrimSpace(strings.TrimPrefix(numPart, sym))
				break
			}
		}
		// Check trailing currency symbol (e.g. "100,00 €").
		if currency == "" {
			for sym, code := range currencySymbol {
				if strings.HasSuffix(numPart, sym) {
					currency = code
					numPart = strings.TrimSpace(strings.TrimSuffix(numPart, sym))
					break
				}
			}
		}
		// Check leading or trailing ISO currency code.
		if currency == "" {
			upper := strings.ToUpper(numPart)
			for word, code := range currencyWord {
				upWord := strings.ToUpper(word)
				if strings.HasPrefix(upper, upWord+" ") {
					currency = code
					numPart = strings.TrimSpace(numPart[len(upWord):])
					break
				}
				if strings.HasSuffix(upper, upWord) {
					prefix := strings.TrimSpace(numPart[:len(numPart)-len(upWord)])
					if prefix != "" {
						currency = code
						numPart = prefix
						break
					}
				}
			}
		}

		amount, ok := parseLocaleDecimal(numPart)
		if !ok {
			continue
		}
		c := &cand{amount: amount, currency: currency}
		if currency != "" && best == nil {
			best = c
		}
		if fallback == nil {
			fallback = c
		}
	}

	chosen := best
	if chosen == nil {
		chosen = fallback
	}
	if chosen == nil {
		return decimal.Zero, ""
	}
	return chosen.amount, chosen.currency
}

// parseAmount returns the float64 representation of parseAmountDecimal for
// audit/log display callers.
func parseAmount(text string) (float64, string) {
	amount, currency := parseAmountDecimal(text)
	return amount.InexactFloat64(), currency
}

// parseSenderName extracts the first "First Last" proper name from text, or "" if none.
func parseSenderName(text string) string {
	m := nameRe.FindStringSubmatch(text)
	if len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// normalize strips amounts and likely proper names from text, lowercases it, and collapses
// whitespace. The resulting "shape" is stable for a given notification type so future
// messages of the same shape match the same allow/deny rule.
func normalize(text string) string {
	t := amountRe.ReplaceAllString(text, "")
	t = nameRe.ReplaceAllString(t, "")
	t = strings.ToLower(t)
	t = multiSpace.ReplaceAllString(t, " ")
	return strings.TrimSpace(t)
}
