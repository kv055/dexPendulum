package lnd

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
)

// FundingLease reserves one wallet input for a prepared transaction.
type FundingLease = walletrpc.UtxoLease

// PreparedFunding is a signed, not broadcast transaction. Persist it durably
// before PublishPreparedFunding. Never recreate it after an ambiguous publish.
type PreparedFunding struct {
	TxID       string
	RawTx      string // base64
	Address    string
	AmountSats uint64
	FeeSats    uint64
	Leases     []*FundingLease
}

// PrepareFunding uses WalletKit available in our pinned LND 0.18.4. In
// particular, it does not rely on newer custom-lock or fee-cap RPC fields that
// older LNDs silently ignore. The absolute fee cap is checked before signing.
func (c *Client) PrepareFunding(ctx context.Context, address string, amount, maxFee, satPerVByte uint64, deadline time.Time) (_ *PreparedFunding, err error) {
	if amount == 0 || amount > 21_000_000*100_000_000 || maxFee == 0 || maxFee > 21_000_000*100_000_000 || satPerVByte == 0 || !time.Now().Before(deadline) {
		return nil, errors.New("invalid funding amount, fee cap, or deadline")
	}
	a, err := btcutil.DecodeAddress(address, c.chain)
	if err != nil || !a.IsForNet(c.chain) {
		return nil, fmt.Errorf("invalid %s funding address", c.chain.Name)
	}
	script, err := txscript.PayToAddrScript(a)
	if err != nil {
		return nil, err
	}
	funded, err := c.wallet.FundPsbt(ctx, &walletrpc.FundPsbtRequest{
		Template:         &walletrpc.FundPsbtRequest_Raw{Raw: &walletrpc.TxTemplate{Outputs: map[string]uint64{address: amount}}},
		Fees:             &walletrpc.FundPsbtRequest_SatPerVbyte{SatPerVbyte: satPerVByte},
		MinConfs:         1,
		SpendUnconfirmed: false,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil {
			return
		}
		c.ReleasePreparedFunding(ctx, PreparedFunding{Leases: funded.LockedUtxos})
	}()
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(funded.FundedPsbt), false)
	if err != nil {
		return nil, fmt.Errorf("funded PSBT: %w", err)
	}
	fee, err := validateFundedPSBT(packet, script, amount, maxFee, int(funded.ChangeOutputIndex))
	if err != nil {
		return nil, err
	}
	if len(funded.LockedUtxos) != len(packet.UnsignedTx.TxIn) {
		return nil, errors.New("funding inputs are not all leased")
	}
	for _, lease := range funded.LockedUtxos {
		if int64(lease.Expiration) <= deadline.Unix() {
			return nil, errors.New("funding input lease does not cover execution deadline")
		}
	}
	if !time.Now().Before(deadline) {
		return nil, errors.New("funding deadline expired before signing")
	}
	finalized, err := c.wallet.FinalizePsbt(ctx, &walletrpc.FinalizePsbtRequest{FundedPsbt: funded.FundedPsbt})
	if err != nil {
		return nil, err
	}
	var signed wire.MsgTx
	reader := bytes.NewReader(finalized.RawFinalTx)
	if err := signed.Deserialize(reader); err != nil {
		return nil, err
	}
	if reader.Len() != 0 {
		return nil, errors.New("trailing signed transaction data")
	}
	// Signing may add scriptSig/witness, but must not change any input,
	// sequence, output, version or locktime from the checked funded PSBT.
	unsigned := signed.Copy()
	for _, in := range unsigned.TxIn {
		in.SignatureScript = nil
		in.Witness = nil
	}
	var actual, expected bytes.Buffer
	if err := unsigned.Serialize(&actual); err != nil {
		return nil, err
	}
	if err := packet.UnsignedTx.Serialize(&expected); err != nil {
		return nil, err
	}
	if !bytes.Equal(actual.Bytes(), expected.Bytes()) {
		return nil, errors.New("finalization changed the checked transaction")
	}
	return &PreparedFunding{TxID: signed.TxHash().String(), RawTx: base64.StdEncoding.EncodeToString(finalized.RawFinalTx), Address: address, AmountSats: amount, FeeSats: fee, Leases: funded.LockedUtxos}, nil
}

// ReleasePreparedFunding unlocks the inputs of a discarded, unpublished transaction.
// After a publish attempt the caller must reconcile the transaction first.
func (c *Client) ReleasePreparedFunding(ctx context.Context, p PreparedFunding) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, lease := range p.Leases {
		// Only release this preparation's leases, never another action's.
		_, _ = c.wallet.ReleaseOutput(cleanup, &walletrpc.ReleaseOutputRequest{Id: lease.Id, Outpoint: lease.Outpoint})
	}
}

func validateFundedPSBT(p *psbt.Packet, script []byte, amount, maxFee uint64, change int) (uint64, error) {
	if p == nil || len(p.Inputs) == 0 || len(p.Inputs) != len(p.UnsignedTx.TxIn) || len(p.UnsignedTx.TxOut) > 2 {
		return 0, errors.New("invalid funding PSBT")
	}
	if change < -1 || change >= len(p.UnsignedTx.TxOut) {
		return 0, errors.New("invalid change output")
	}
	var inTotal, outTotal, paid int64
	for i, in := range p.Inputs {
		utxo := in.WitnessUtxo
		if utxo == nil && in.NonWitnessUtxo != nil {
			prev := p.UnsignedTx.TxIn[i].PreviousOutPoint
			if in.NonWitnessUtxo.TxHash() != prev.Hash || int(prev.Index) >= len(in.NonWitnessUtxo.TxOut) {
				return 0, errors.New("invalid input transaction")
			}
			utxo = in.NonWitnessUtxo.TxOut[prev.Index]
		}
		if utxo == nil || utxo.Value <= 0 || utxo.Value > 21_000_000*100_000_000 {
			return 0, errors.New("missing or invalid input value")
		}
		inTotal += utxo.Value
		if inTotal > 21_000_000*100_000_000 {
			return 0, errors.New("input sum out of range")
		}
	}
	for i, out := range p.UnsignedTx.TxOut {
		if out.Value < 0 || out.Value > 21_000_000*100_000_000 {
			return 0, errors.New("output value out of range")
		}
		outTotal += out.Value
		if i == change {
			continue
		}
		if !bytes.Equal(out.PkScript, script) {
			return 0, errors.New("unexpected funding output")
		}
		paid += out.Value
	}
	if paid != int64(amount) || outTotal > inTotal || inTotal-outTotal <= 0 || uint64(inTotal-outTotal) > maxFee {
		return 0, errors.New("funding output or miner fee exceeds accepted limits")
	}
	return uint64(inTotal - outTotal), nil
}

func (c *Client) PublishPreparedFunding(ctx context.Context, p PreparedFunding, deadline time.Time) error {
	return c.PublishPreparedFundingWithLabel(ctx, p, "bisq-funding", deadline)
}

func (c *Client) PublishPreparedFundingWithLabel(ctx context.Context, p PreparedFunding, label string, deadline time.Time) error {
	if !time.Now().Before(deadline) {
		return errors.New("funding deadline expired before broadcast")
	}
	raw, err := base64.StdEncoding.DecodeString(p.RawTx)
	if err != nil {
		return err
	}
	var tx wire.MsgTx
	reader := bytes.NewReader(raw)
	if err := tx.Deserialize(reader); err != nil {
		return err
	}
	if reader.Len() != 0 || tx.TxHash().String() != p.TxID {
		return errors.New("prepared funding hash mismatch")
	}
	if label == "" {
		label = "bisq-funding"
	}
	reply, err := c.wallet.PublishTransaction(ctx, &walletrpc.Transaction{TxHex: raw, Label: label})
	if err != nil {
		return err
	}
	if reply.PublishError != "" {
		return fmt.Errorf("publish funding: %s", reply.PublishError)
	}
	return nil
}

// PreparedFundingPublished only queries the saved hash; it never sends coins.
func (c *Client) PreparedFundingPublished(ctx context.Context, p PreparedFunding) (bool, error) {
	reply, err := c.wallet.GetTransaction(ctx, &walletrpc.GetTransactionRequest{Txid: p.TxID})
	if err != nil {
		return false, err
	}
	if reply.TxHash != p.TxID {
		return false, errors.New("LND returned a different funding transaction")
	}
	return true, nil
}

// TradeFunder separates wallet selection and signing from broadcast so the
// caller can record the exact transaction identity and enforce the trade cap.
type TradeFunder interface {
	PrepareFunding(context.Context, string, uint64, uint64, uint64, time.Time) (*PreparedFunding, error)
	PublishPreparedFundingWithLabel(context.Context, PreparedFunding, string, time.Time) error
	ReleasePreparedFunding(context.Context, PreparedFunding)
}

func FundTrade(ctx context.Context, w TradeFunder, address string, amount, maxFee, rate int64, label string, record func(PreparedFunding) error) (*PreparedFunding, error) {
	if w == nil || address == "" || amount <= 0 || maxFee <= 0 || rate <= 0 || label == "" || record == nil {
		return nil, errors.New("missing on-chain trade funding terms or fee cap")
	}
	deadline := time.Now().Add(3 * time.Minute)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	p, err := w.PrepareFunding(ctx, address, uint64(amount), uint64(maxFee), uint64(rate), deadline)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.New("missing prepared trade transaction")
	}
	if p.Address != address || p.AmountSats != uint64(amount) || strings.TrimSpace(p.TxID) == "" || p.FeeSats == 0 || p.FeeSats > uint64(maxFee) {
		w.ReleasePreparedFunding(ctx, *p)
		return nil, errors.New("prepared trade transaction exceeds accepted terms")
	}
	if err = ctx.Err(); err == nil {
		err = record(*p)
	}
	if err != nil {
		w.ReleasePreparedFunding(ctx, *p)
		return nil, err
	}
	// Once attempted, a failed response is ambiguous. Keep the intent and
	// never recreate a payment from an inconclusive wallet lookup.
	if err = w.PublishPreparedFundingWithLabel(ctx, *p, label, deadline); err != nil {
		return nil, err
	}
	return p, nil
}
