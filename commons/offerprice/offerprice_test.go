package offerprice

import "testing"

func TestIsPlaceholder(t *testing.T) {
	for _, tc := range []struct {
		exchange, direction, id string
		want                    bool
	}{
		{"peachbitcoin", "bid", "42", true},
		{"peachbitcoin", "bid", "bid:42", false},
		{"peachbitcoin", "ask", "42", false},
		{"bisq", "bid", "42", false},
		{"", "", "", false},
	} {
		if got := IsPlaceholder(tc.exchange, tc.direction, tc.id); got != tc.want {
			t.Errorf("IsPlaceholder(%q, %q, %q) = %t, want %t", tc.exchange, tc.direction, tc.id, got, tc.want)
		}
	}
}
