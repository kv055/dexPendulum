package bitcoin

import (
	"bytes"
	"commons/apierror"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

var ErrFundingUnconfirmed = errors.New("funding transaction is not sufficiently confirmed")

type FundingProof struct {
	TxID          string `json:"txid"`
	Address       string `json:"address"`
	AmountSats    uint64 `json:"amount_sats"`
	Confirmations int64  `json:"confirmations"`
}

// ProveFunding checks the transaction hash and actual output scripts locally.
// A withdrawal status, wallet balance, or txid alone is not proof of payment.
// When a local Bitcoin Core RPC client is configured, ProveFunding prefers it
// and falls back to mempool.space if the pruned node does not hold the tx.
func (ndf *NetworkDataFetcher) ProveFunding(ctx context.Context, txid, address string, minimumSats uint64, confirmations int64) (*FundingProof, error) {
	return ndf.proveFunding(ctx, txid, address, minimumSats, confirmations, "")
}

// ProveRefund additionally binds the payment to the trade's escrow deposit.
func (ndf *NetworkDataFetcher) ProveRefund(ctx context.Context, txid, address string, minimumSats uint64, deposit string) (*FundingProof, error) {
	if len(deposit) != 64 {
		return nil, errors.New("missing escrow deposit ID")
	}
	return ndf.proveFunding(ctx, txid, address, minimumSats, 1, deposit)
}

func (ndf *NetworkDataFetcher) proveFunding(ctx context.Context, txid, address string, minimumSats uint64, confirmations int64, deposit string) (*FundingProof, error) {
	txid = strings.ToLower(strings.TrimSpace(txid))
	if len(txid) != 64 || minimumSats == 0 || minimumSats > 21_000_000*100_000_000 || confirmations < 1 {
		return nil, errors.New("invalid funding proof request")
	}
	if _, err := hex.DecodeString(txid); err != nil {
		return nil, err
	}
	a, err := btcutil.DecodeAddress(address, &chaincfg.MainNetParams)
	if err != nil || !a.IsForNet(&chaincfg.MainNetParams) {
		return nil, errors.New("invalid mainnet funding address")
	}
	script, err := txscript.PayToAddrScript(a)
	if err != nil {
		return nil, err
	}

	verifyRawTx := func(rawHex string) (uint64, error) {
		decoded, err := hex.DecodeString(strings.TrimSpace(rawHex))
		if err != nil || len(decoded) > 4_000_000 {
			return 0, errors.New("invalid funding transaction encoding")
		}
		var tx wire.MsgTx
		reader := bytes.NewReader(decoded)
		if err := tx.Deserialize(reader); err != nil {
			return 0, err
		}
		if reader.Len() != 0 || tx.TxHash().String() != txid {
			return 0, errors.New("funding transaction hash mismatch")
		}
		if deposit != "" {
			if len(tx.TxIn) != 1 || !strings.EqualFold(tx.TxIn[0].PreviousOutPoint.Hash.String(), deposit) {
				return 0, errors.New("refund does not spend the trade deposit")
			}
		}
		var paid, total uint64
		for _, out := range tx.TxOut {
			if out.Value < 0 || out.Value > 21_000_000*100_000_000 {
				return 0, errors.New("invalid transaction output amount")
			}
			total += uint64(out.Value)
			if total > 21_000_000*100_000_000 {
				return 0, errors.New("transaction output sum out of range")
			}
			if bytes.Equal(out.PkScript, script) {
				paid += uint64(out.Value)
			}
		}
		if paid < minimumSats {
			return 0, fmt.Errorf("funding output pays %d sats; need %d", paid, minimumSats)
		}
		return paid, nil
	}

	if ndf.coreRPC != nil {
		if rawHex, confs, found, rpcErr := ndf.coreRPC.GetRawTransaction(ctx, txid); rpcErr == nil && found {
			paid, err := verifyRawTx(rawHex)
			if err != nil {
				return nil, err
			}
			if confs < confirmations {
				return nil, ErrFundingUnconfirmed
			}
			return &FundingProof{TxID: txid, Address: address, AmountSats: paid, Confirmations: confs}, nil
		}
	}

	get := func(path string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ndf.apiBase()+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ndf.userAgent)
		resp, err := ndf.client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, ErrFundingUnconfirmed
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("chain proof: %w", apierror.FromResponse(resp, "the block explorer"))
		}
		return io.ReadAll(io.LimitReader(resp.Body, 8_000_001))
	}
	raw, err := get("/api/tx/" + txid + "/hex")
	if err != nil {
		return nil, err
	}
	paid, err := verifyRawTx(string(raw))
	if err != nil {
		return nil, err
	}
	raw, err = get("/api/tx/" + txid + "/status")
	if err != nil {
		return nil, err
	}
	var status struct {
		Confirmed bool  `json:"confirmed"`
		Height    int64 `json:"block_height"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	if !status.Confirmed || status.Height <= 0 {
		return nil, ErrFundingUnconfirmed
	}
	tip, err := ndf.fetchTipHeight(ctx)
	if err != nil {
		return nil, err
	}
	if tip < status.Height || tip-status.Height+1 < confirmations {
		return nil, ErrFundingUnconfirmed
	}
	return &FundingProof{TxID: txid, Address: address, AmountSats: paid, Confirmations: tip - status.Height + 1}, nil
}
