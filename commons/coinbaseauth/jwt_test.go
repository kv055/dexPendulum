package coinbaseauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func TestBuildJWTSupportsEd25519(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	token, err := BuildJWT("organizations/test/apiKeys/key", base64.StdEncoding.EncodeToString(privateKey), "GET", "api.coinbase.com", "/v2/accounts/BTC")
	if err != nil {
		t.Fatalf("BuildJWT: %v", err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts, want 3", len(parts))
	}
	headerRaw, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var header map[string]any
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		t.Fatal(err)
	}
	if header["alg"] != "EdDSA" {
		t.Fatalf("alg = %v, want EdDSA", header["alg"])
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(publicKey, []byte(parts[0]+"."+parts[1]), signature) {
		t.Fatal("JWT Ed25519 signature did not verify")
	}
}

func TestBuildJWTSupportsES256AndRejectsNonP256(t *testing.T) {
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(p256Key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	tokenStr, err := BuildJWT("organizations/test/apiKeys/ec", string(pemBytes), "POST", "api.coinbase.com", "/api/v3/brokerage/orders")
	if err != nil {
		t.Fatalf("BuildJWT ES256: %v", err)
	}
	parsed, err := jwt.Parse(tokenStr, func(tok *jwt.Token) (any, error) {
		if tok.Method.Alg() != "ES256" {
			t.Fatalf("alg = %s, want ES256", tok.Method.Alg())
		}
		return &p256Key.PublicKey, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("ES256 token failed verification: err=%v valid=%v", err, parsed != nil && parsed.Valid)
	}

	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der384, err := x509.MarshalECPrivateKey(p384Key)
	if err != nil {
		t.Fatal(err)
	}
	pem384 := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der384})
	if _, err := BuildJWT("organizations/test/apiKeys/ec384", string(pem384), "GET", "api.coinbase.com", "/v2/accounts"); err == nil {
		t.Fatal("expected non-P-256 EC key to be rejected")
	}
}
