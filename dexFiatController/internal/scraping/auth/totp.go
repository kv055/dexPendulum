package auth

import (
	"fmt"
	"time"

	"github.com/pquerna/otp/totp"
)

// TOTPCode returns the current six-digit code for a base32 secret.
func TOTPCode(secret string) (string, error) {
	if secret == "" {
		return "", fmt.Errorf("no TOTP secret configured")
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		return "", fmt.Errorf("generate TOTP code: %w", err)
	}
	return code, nil
}
