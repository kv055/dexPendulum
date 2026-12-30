package auth

import (
	"testing"
	"time"

	"dexFiatController/internal/scraping/connector"

	"github.com/pquerna/otp/totp"
)

func TestResolverGeneratesTOTPInProcess(t *testing.T) {
	const secret = "JBSWY3DPEHPK3PXP"
	pref := connector.TwoFAPreference{Primary: connector.TwoFATOTP, Secondary: connector.TwoFANone, Fallback: connector.TwoFANone}
	code, err := NewResolver(secret, nil, nil, nil).ResolveChallenge(t.Context(), "paypal", pref)
	if err != nil || len(code) != 6 || !totp.Validate(code, secret) {
		t.Fatalf("code = %q, %v at %s", code, err, time.Now())
	}
	for _, bad := range []string{"", "not base32!"} {
		if code, err := NewResolver(bad, nil, nil, nil).ResolveChallenge(t.Context(), "paypal", pref); err == nil {
			t.Fatalf("secret %q gave code %q", bad, code)
		}
	}
}
