package robosats

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
)

// verifyActionSignature mirrors verify_signed_message in the RoboSats v0.8.9
// coordinator (api/utils.py): the signature must come from the robot's
// registered primary key, and the text is cut out after this exact header.
func verifyActionSignature(publicKey, signed string) (string, error) {
	keyring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(publicKey))
	if err != nil {
		return "", err
	}
	block, _ := clearsign.Decode([]byte(signed))
	if block == nil {
		return "", fmt.Errorf("not a clear-signed message: %q", signed)
	}
	sig, signer, err := openpgp.VerifyDetachedSignature(keyring, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body, nil)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(sig.IssuerFingerprint, signer.PrimaryKey.Fingerprint) {
		return "", fmt.Errorf("not signed with the primary key")
	}
	_, rest, ok := strings.Cut(signed, "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n")
	if !ok {
		return "", fmt.Errorf("unexpected header: %q", signed)
	}
	text, _, _ := strings.Cut(rest, "-----BEGIN PGP SIGNATURE-----")
	return strings.TrimSpace(text), nil
}

// signingCoordinator accepts order actions only with a valid v0.8.9 signature.
func signingCoordinator(t *testing.T, robot *Identity, alias string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/robot/" {
			_ = json.NewEncoder(w).Encode(map[string]any{"public_key": robot.PublicKeyArmored, "encrypted_private_key": robot.EncPrivKeyArmored})
			return
		}
		var body struct{ Action, Signature string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode action: %v", err)
		}
		want := fmt.Sprintf("%s:%s:%s", body.Action, r.URL.Query().Get("order_id"), alias)
		if text, err := verifyActionSignature(robot.PublicKeyArmored, body.Signature); err != nil || text != want {
			t.Errorf("signature covers %q (%v), want %q", text, err, want)
			http.Error(w, `{"bad_request":"The signature is not valid"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":42,"type":0,"status":3}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOrderActionsAreSignedWithRegisteredRobotKey(t *testing.T) {
	registered, err := NewIdentity("signing-robot")
	if err != nil {
		t.Fatal(err)
	}
	srv := signingCoordinator(t, registered, "lake")
	// A client that never talked to the coordinator holds no registered keys
	// yet. It must fetch them, not sign with a pair it just made up.
	for action, call := range map[string]func(*Client) error{
		"take": func(c *Client) error {
			_, err := c.TakeOfferWithAmount(context.Background(), "42", "100")
			return err
		},
		"confirm": func(c *Client) error {
			_, err := c.ConfirmFiatReceived(context.Background(), "42")
			return err
		},
	} {
		c := NewClient(Config{BaseURL: srv.URL, AuthToken: "signing-robot"})
		c.alias = "lake"
		if err := call(c); err != nil {
			t.Errorf("%s: %v", action, err)
		}
	}
}

func TestSigningAlias(t *testing.T) {
	const (
		lakeHost = "4t4jxmivv6uqej6xzx2jx3fxh75gtt65v3szjoqmc4ugdlhipzdat6yd"
		moonHost = "otmoonrndnrddqdlhu6b36heunmbyw3cgvadqo2oqeau3656wfv7fwad"
		lakeURL  = "http://" + lakeHost + ".onion"
		moonURL  = "http://" + moonHost + ".onion"
	)
	c := &Coordinator{Registry: map[string]string{"lake": lakeURL, lakeHost: lakeURL, "configured": lakeURL, moonHost: moonURL}}
	for _, tc := range []struct{ id, url, want string }{
		{"lake", lakeURL, "lake"},
		{lakeHost, lakeURL, "lake"},
		{"configured", lakeURL, "lake"},
		{moonHost, moonURL, ""},
	} {
		if got := c.signingAlias(tc.id, tc.url); got != tc.want {
			t.Errorf("signingAlias(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestCheckRefusesCoordinatorItCannotSignFor(t *testing.T) {
	const host = "otmoonrndnrddqdlhu6b36heunmbyw3cgvadqo2oqeau3656wfv7fwad"
	c := reviewCoordinator(&fakeOrderAPI{}, &fakeWallet{}, &memoryStore{})
	c.Registry = map[string]string{host: "http://" + host + ".onion"}
	req := reviewRequest()
	req.CoordinatorID = host
	if err := c.Check(context.Background(), req); err == nil || !strings.Contains(err.Error(), "federation") {
		t.Fatalf("err = %v, want a refusal before any payment", err)
	}
}
