package bisq

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// wireCase is one client call against a daemon that answers with fixed bytes.
// Every case in testdata/wire.json was recorded with the hand-built descriptors
// this client used before commons/bisqpb. Those wrote request fields in random
// order, so the recorded requests have their fields sorted by number, which is the
// order generated code always writes.
type wireCase struct {
	Name     string            `json:"name"`     // wireCalls key, optionally followed by "/variant"
	Replies  map[string]string `json:"replies"`  // hex reply per method path
	Requests []string          `json:"requests"` // "method path hex", in call order
	Result   json.RawMessage   `json:"result"`
	Error    string            `json:"error,omitempty"`
}

var wireDeadline = time.UnixMilli(4102444800123)

var wireCalls = map[string]func(context.Context, *Client) (any, error){
	"Version":            func(ctx context.Context, c *Client) (any, error) { return c.Version(ctx) },
	"GetNetworkStatus":   func(ctx context.Context, c *Client) (any, error) { return c.GetNetworkStatus(ctx) },
	"GetMyOffers":        func(ctx context.Context, c *Client) (any, error) { return c.GetMyOffers(ctx, "SELL", "") },
	"GetPaymentAccounts": func(ctx context.Context, c *Client) (any, error) { return c.GetPaymentAccounts(ctx) },
	"GetPaymentMethods":  func(ctx context.Context, c *Client) (any, error) { return c.GetPaymentMethods(ctx) },
	"GetPaymentAccountForm": func(ctx context.Context, c *Client) (any, error) {
		return c.GetPaymentAccountForm(ctx, "REVOLUT")
	},
	"CreatePaymentAccount": func(ctx context.Context, c *Client) (any, error) {
		return c.CreatePaymentAccount(ctx, `{"paymentMethodId":"REVOLUT"}`)
	},
	"CreateSepaPaymentAccount": func(ctx context.Context, c *Client) (any, error) {
		return c.CreateSepaPaymentAccount(ctx, SepaAccountParams{
			AccountName: "Main", HolderName: "Jürgen Muster", IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX", CountryCode: "DE",
		})
	},
	"DeletePaymentAccount": func(ctx context.Context, c *Client) (any, error) { return nil, c.DeletePaymentAccount(ctx, "acct-1") },
	"TakeOffer": func(ctx context.Context, c *Client) (any, error) {
		return c.TakeOffer(ctx, "offer-1", TakeOfferParams{PaymentAccountID: "acct-1", AmountSats: 1_000_000})
	},
	"QuoteTakeOffer": func(ctx context.Context, c *Client) (any, error) {
		return c.QuoteTakeOffer(ctx, "offer-1", QuoteTakeOfferParams{PaymentAccountID: "acct-1", TakerFeeCurrencyCode: "BSQ", AmountSats: 1_000_000})
	},
	"GuardedTakeOffer": func(ctx context.Context, c *Client) (any, error) {
		return c.GuardedTakeOffer(ctx, "offer-1", GuardedTakeOfferParams{
			PaymentAccountID: "acct-1", AmountSats: 1_000_000, MaxWalletDebitSats: 1_200_000, MinVolumeAsLong: 4_900_000, DeadlineAt: wireDeadline,
		})
	},
	"GetOpenPositions": func(ctx context.Context, c *Client) (any, error) { return c.GetOpenPositions(ctx) },
	"GetPosition":      func(ctx context.Context, c *Client) (any, error) { return c.GetPosition(ctx, "trade-1") },
	"ConfirmPaymentReceived": func(ctx context.Context, c *Client) (any, error) {
		return nil, c.ConfirmPaymentReceived(ctx, "trade-1")
	},
	"WithdrawFunds": func(ctx context.Context, c *Client) (any, error) {
		return nil, c.WithdrawFunds(ctx, "trade-1", "bc1qpool", "hedgeless-deposit-return-42")
	},
	"CreatePosition": func(ctx context.Context, c *Client) (any, error) {
		return c.CreatePosition(ctx, CreatePositionParams{
			Direction: "BUY", Price: "50000.5", UseMarketBasedPrice: true, MarketPriceMarginPct: -1.25, AmountSats: 2_000_000,
			MinAmountSats: 1_000_000, BuyerSecurityDepositPct: 15, TriggerPrice: "0",
		})
	},
	"GetFundingAddresses": func(ctx context.Context, c *Client) (any, error) { return c.GetFundingAddresses(ctx) },
	"GetBalances":         func(ctx context.Context, c *Client) (any, error) { return c.GetBalances(ctx, "BTC") },
	"GetTransactions":     func(ctx context.Context, c *Client) (any, error) { return c.GetTransactions(ctx) },
	"SendBtc": func(ctx context.Context, c *Client) (any, error) {
		return c.SendBtc(ctx, "bc1qdest", "0.00500000", "12", "note")
	},
	"UnlockWallet":         func(ctx context.Context, c *Client) (any, error) { return nil, c.UnlockWallet(ctx, "pw", 600) },
	"RemoveWalletPassword": func(ctx context.Context, c *Client) (any, error) { return nil, c.RemoveWalletPassword(ctx, "pw") },
}

func TestWireFormatUnchanged(t *testing.T) {
	raw, err := os.ReadFile("testdata/wire.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []wireCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, want := range cases {
		call, _, _ := strings.Cut(want.Name, "/")
		covered[call] = true
		t.Run(want.Name, func(t *testing.T) {
			got := runWireCase(t, want.Name, want.Replies)
			if gotJSON, wantJSON := wireJSON(t, got), wireJSON(t, want); gotJSON != wantJSON {
				t.Fatalf("wire case changed\n got %s\nwant %s", gotJSON, wantJSON)
			}
		})
	}
	for call := range wireCalls {
		if !covered[call] {
			t.Errorf("no recorded case for %s", call)
		}
	}
}

func runWireCase(t *testing.T, name string, replies map[string]string) wireCase {
	t.Helper()
	got := wireCase{Name: name, Replies: replies}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		if md, _ := metadata.FromIncomingContext(stream.Context()); strings.Join(md.Get("password"), ",") != "api-pw" {
			return fmt.Errorf("password metadata = %q", md.Get("password"))
		}
		var req []byte
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		got.Requests = append(got.Requests, method+" "+hex.EncodeToString(req))
		reply, err := hex.DecodeString(replies[method])
		if err != nil {
			return err
		}
		return stream.SendMsg(reply)
	}))
	go func() { _ = srv.Serve(lis) }()

	call, _, _ := strings.Cut(name, "/")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, callErr := wireCalls[call](ctx, NewClient(lis.Addr().String(), "api-pw"))
	srv.Stop() // waits for the handler, so got.Requests is complete
	if got.Result, err = json.Marshal(result); err != nil {
		t.Fatal(err)
	}
	if callErr != nil {
		// protobuf-go picks a normal or a non-breaking space per build.
		got.Error = strings.ReplaceAll(callErr.Error(), "\u00a0", " ")
	}
	return got
}

func wireJSON(t *testing.T, c wireCase) string {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) { return v.([]byte), nil }
func (rawCodec) Unmarshal(b []byte, v any) error {
	*(v.(*[]byte)) = append([]byte(nil), b...)
	return nil
}
func (rawCodec) Name() string { return "proto" }
