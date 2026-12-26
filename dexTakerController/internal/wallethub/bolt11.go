package lnd

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lightningnetwork/lnd/zpay32"
)

// DecodeBOLT11 decodes and cryptographically verifies a Bitcoin mainnet BOLT-11
// invoice locally using LND's official zpay32 package (no network round-trip).
func DecodeBOLT11(paymentRequest string) (*DecodedInvoice, error) {
	raw := strings.TrimSpace(paymentRequest)
	if raw == "" {
		return nil, fmt.Errorf("payment request is required")
	}
	inv, err := zpay32.Decode(raw, &chaincfg.MainNetParams)
	if err != nil {
		return nil, fmt.Errorf("decode BOLT11 invoice: %w", err)
	}
	if inv.Destination == nil {
		return nil, fmt.Errorf("decode BOLT11 invoice: missing destination pubkey")
	}
	if inv.PaymentHash == nil {
		return nil, fmt.Errorf("decode BOLT11 invoice: missing payment hash")
	}
	out := &DecodedInvoice{
		Destination: hex.EncodeToString(inv.Destination.SerializeCompressed()),
		PaymentHash: hex.EncodeToString(inv.PaymentHash[:]),
		Timestamp:   strconv.FormatInt(inv.Timestamp.Unix(), 10),
		Expiry:      strconv.FormatInt(int64(inv.Expiry()/time.Second), 10),
	}
	if inv.MilliSat != nil {
		msat := int64(*inv.MilliSat)
		out.NumMSatoshis = strconv.FormatInt(msat, 10)
		out.NumSatoshis = strconv.FormatInt(msat/1000, 10)
	} else {
		out.NumSatoshis = "0"
		out.NumMSatoshis = "0"
	}
	return out, nil
}
