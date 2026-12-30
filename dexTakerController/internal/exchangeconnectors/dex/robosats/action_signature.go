package robosats

import (
	"bytes"
	"context"
	"crypto"
	"fmt"

	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// orderAction builds the body of an order action (take, confirm). Since v0.8.9
// coordinators refuse actions without a "signature": the text
// "<action>:<order id>:<coordinator alias>" clear-signed with the robot's
// registered PGP key. Older coordinators ignore the field.
func (c *Client) orderAction(ctx context.Context, action, orderID string) (map[string]any, error) {
	body := map[string]any{"action": action}
	if c.alias == "" {
		// Not bound to a federation coordinator, so there is no name to sign for.
		return body, nil
	}
	c.identityMu.Lock()
	registered := c.identityPinned || c.identityRegistered
	c.identityMu.Unlock()
	if !registered {
		// robotIdentity would invent a new key pair, whose signature the
		// coordinator rejects. GetRobot loads the registered one.
		if _, err := c.GetRobot(ctx); err != nil {
			return nil, err
		}
	}
	signature, err := c.clearSign(fmt.Sprintf("%s:%s:%s", action, orderID, c.alias))
	if err != nil {
		return nil, err
	}
	body["signature"] = signature
	return body, nil
}

// clearSign signs text with the robot's primary key. Coordinators cut the text
// out after an exact "Hash: SHA512" header, so the digest must stay SHA-512.
func (c *Client) clearSign(text string) (string, error) {
	self, err := c.unlockedSelf()
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, self.PrivateKey, &packet.Config{DefaultHash: crypto.SHA512})
	if err != nil {
		return "", fmt.Errorf("robosats: sign order action: %w", err)
	}
	if _, err := w.Write([]byte(text)); err != nil {
		return "", fmt.Errorf("robosats: sign order action: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("robosats: sign order action: %w", err)
	}
	return out.String(), nil
}
