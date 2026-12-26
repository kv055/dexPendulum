// Package coinbaseauth builds short-lived CDP API JWTs for Coinbase App and
// Advanced Trade endpoints. Coinbase currently issues both ES256 and Ed25519
// keys, so callers must not assume that every private key is an EC PEM.
package coinbaseauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// BuildJWT signs a Coinbase CDP JWT for method, host and path. Query parameters
// must be omitted from path because Coinbase signs only the request path.
func BuildJWT(keyName, privateKey, method, host, path string) (string, error) {
	key, signingMethod, err := parsePrivateKey(privateKey)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("coinbase JWT nonce: %w", err)
	}
	tok := jwt.NewWithClaims(signingMethod, jwt.MapClaims{
		"iss": "cdp",
		"sub": keyName,
		"nbf": now,
		"exp": now + 120,
		"uri": strings.ToUpper(method) + " " + host + path,
	})
	tok.Header["kid"] = keyName
	tok.Header["nonce"] = hex.EncodeToString(nonce)
	signed, err := tok.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("coinbase JWT sign: %w", err)
	}
	return signed, nil
}

func parsePrivateKey(raw string) (any, jwt.SigningMethod, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), `\n`, "\n")
	if block, _ := pem.Decode([]byte(normalized)); block != nil {
		if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			if key.Curve != elliptic.P256() {
				return nil, nil, fmt.Errorf("coinbase JWT: EC key must use P-256 curve")
			}
			return key, jwt.SigningMethodES256, nil
		}
		if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			switch key := parsed.(type) {
			case *ecdsa.PrivateKey:
				if key.Curve != elliptic.P256() {
					return nil, nil, fmt.Errorf("coinbase JWT: EC key must use P-256 curve")
				}
				return key, jwt.SigningMethodES256, nil
			case ed25519.PrivateKey:
				return key, jwt.SigningMethodEdDSA, nil
			}
		}
	}

	decoded, err := base64.StdEncoding.DecodeString(normalized)
	if err == nil {
		switch len(decoded) {
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(decoded), jwt.SigningMethodEdDSA, nil
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(decoded), jwt.SigningMethodEdDSA, nil
		}
	}
	return nil, nil, fmt.Errorf("coinbase JWT: private key must be a P-256 EC/Ed25519 PEM or base64 Ed25519 key")
}
