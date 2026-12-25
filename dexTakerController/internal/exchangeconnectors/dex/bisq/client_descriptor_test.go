package bisq

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestVersionDescriptor(t *testing.T) {
	if msg := newMessage("GetVersionRequest"); msg == nil {
		t.Fatal("descriptor missing GetVersionRequest")
	}
	reply := newMessage("GetVersionReply")
	if reply.Descriptor().Fields().ByName("version") == nil {
		t.Fatal("descriptor missing GetVersionReply.version")
	}
}

func TestNetworkStatusDescriptorAndRequireNetworkReady(t *testing.T) {
	for _, name := range []string{"GetNetworkStatusRequest", "GetNetworkStatusReply"} {
		if msg := newMessage(name); msg == nil {
			t.Fatalf("descriptor missing message %s", name)
		}
	}
	var st NetworkStatus
	type rawCodec struct{}
	encode := func(s NetworkStatus) []byte {
		var b []byte
		if s.P2PPeers != 0 {
			b = protowire.AppendTag(b, 1, protowire.VarintType)
			b = protowire.AppendVarint(b, uint64(s.P2PPeers))
		}
		if s.P2PBootstrapped {
			b = protowire.AppendTag(b, 2, protowire.VarintType)
			b = protowire.AppendVarint(b, 1)
		}
		if s.P2PLastMessageAgeMs != 0 {
			b = protowire.AppendTag(b, 3, protowire.VarintType)
			b = protowire.AppendVarint(b, uint64(s.P2PLastMessageAgeMs))
		}
		if s.BTCPeers != 0 {
			b = protowire.AppendTag(b, 4, protowire.VarintType)
			b = protowire.AppendVarint(b, uint64(s.BTCPeers))
		}
		if s.BTCChainHeight != 0 {
			b = protowire.AppendTag(b, 5, protowire.VarintType)
			b = protowire.AppendVarint(b, uint64(s.BTCChainHeight))
		}
		if s.BTCChainSynced {
			b = protowire.AppendTag(b, 6, protowire.VarintType)
			b = protowire.AppendVarint(b, 1)
		}
		if s.DAOStateReadyAndInSync {
			b = protowire.AppendTag(b, 7, protowire.VarintType)
			b = protowire.AppendVarint(b, 1)
		}
		return b
	}
	_ = rawCodec{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(testRawCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		var req []byte
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		if method != "/io.bisq.protobuffer.Wallets/GetNetworkStatus" {
			return fmt.Errorf("unexpected method %s", method)
		}
		return stream.SendMsg(encode(st))
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	client := NewClient(lis.Addr().String(), "pw")
	st = NetworkStatus{P2PPeers: 8, P2PBootstrapped: true, P2PLastMessageAgeMs: 5000, BTCPeers: 6, BTCChainHeight: 900000, BTCChainSynced: true, DAOStateReadyAndInSync: true}
	if err := client.RequireNetworkReady(context.Background()); err != nil {
		t.Fatalf("healthy daemon rejected: %v", err)
	}
	st.P2PPeers = 0
	if err := client.RequireNetworkReady(context.Background()); err == nil || !strings.Contains(err.Error(), "0 P2P peers") {
		t.Fatalf("0 P2P peers err = %v", err)
	}
	st.P2PPeers = 8
	st.BTCChainSynced = false
	if err := client.RequireNetworkReady(context.Background()); err == nil || !strings.Contains(err.Error(), "not synced") {
		t.Fatalf("unsynced BTC err = %v", err)
	}
	st.BTCChainSynced = true
	st.DAOStateReadyAndInSync = false
	if err := client.RequireNetworkReady(context.Background()); err == nil || !strings.Contains(err.Error(), "DAO") {
		t.Fatalf("unsynced DAO err = %v", err)
	}
}

type testRawCodec struct{}

func (testRawCodec) Marshal(v any) ([]byte, error)   { return v.([]byte), nil }
func (testRawCodec) Unmarshal(b []byte, v any) error { *(v.(*[]byte)) = append([]byte(nil), b...); return nil }
func (testRawCodec) Name() string                    { return "proto" }

// TestFundingAddressDescriptor builds the proto descriptor (protodesc.NewFile panics on
// a malformed set) and verifies the new Wallets/GetFundingAddresses messages resolve.
func TestFundingAddressDescriptor(t *testing.T) {
	for _, name := range []string{"GetFundingAddressesRequest", "GetFundingAddressesReply", "AddressBalanceInfo"} {
		if msg := newMessage(name); msg == nil {
			t.Fatalf("descriptor missing message %s", name)
		}
	}
}

func TestWithdrawFundsDescriptor(t *testing.T) {
	for _, name := range []string{"WithdrawFundsRequest", "WithdrawFundsReply"} {
		if msg := newMessage(name); msg == nil {
			t.Fatalf("descriptor missing message %s", name)
		}
	}
	req := newMessage("WithdrawFundsRequest")
	setString(req, "trade_id", "trade-1")
	setString(req, "address", "bc1qpool")
	setString(req, "memo", "hedgeless-deposit-return-42")
	if got := stringField(req, "trade_id"); got != "trade-1" {
		t.Fatalf("trade_id = %q", got)
	}
	if got := stringField(req, "address"); got != "bc1qpool" {
		t.Fatalf("address = %q", got)
	}
}

func TestTradeInfoPaymentStateDescriptor(t *testing.T) {
	msg := newMessage("TradeInfo")
	setString(msg, "phase", "FIAT_SENT")
	setBool(msg, "is_payment_started_message_sent", true)
	setBool(msg, "is_payment_received_message_sent", true)
	setBool(msg, "is_payout_published", true)

	trade := tradeFromMessage(msg)
	if !trade.IsPaymentStartedMessageSent {
		t.Fatal("payment-started signal was not decoded")
	}
	if !trade.IsPaymentReceivedMessageSent {
		t.Fatal("payment-received signal was not decoded")
	}
	if !trade.IsPayoutPublished {
		t.Fatal("payout-published signal was not decoded")
	}
}

// TestPaymentAccountMutationDescriptor verifies the patched CreateSepaPaymentAccount /
// DeletePaymentAccount messages resolve and their request fields are settable.
func TestPaymentAccountMutationDescriptor(t *testing.T) {
	for _, name := range []string{
		"GetPaymentMethodsRequest", "GetPaymentMethodsReply",
		"GetPaymentAccountFormRequest", "GetPaymentAccountFormReply",
		"CreatePaymentAccountRequest", "CreatePaymentAccountReply",
		"CreateSepaPaymentAccountRequest", "CreateSepaPaymentAccountReply",
		"DeletePaymentAccountRequest", "DeletePaymentAccountReply",
	} {
		if msg := newMessage(name); msg == nil {
			t.Fatalf("descriptor missing message %s", name)
		}
	}

	formReq := newMessage("GetPaymentAccountFormRequest")
	setString(formReq, "payment_method_id", "REVOLUT")
	if got := stringField(formReq, "payment_method_id"); got != "REVOLUT" {
		t.Fatalf("payment_method_id = %q", got)
	}
	createReq := newMessage("CreatePaymentAccountRequest")
	setString(createReq, "payment_account_form", `{"paymentMethodId":"REVOLUT"}`)
	if got := stringField(createReq, "payment_account_form"); got == "" {
		t.Fatal("generic payment_account_form was not set")
	}

	req := newMessage("CreateSepaPaymentAccountRequest")
	setString(req, "account_name", "Main")
	setString(req, "holder_name", "Alice")
	setString(req, "iban", "DE89370400440532013000")
	setString(req, "bic", "COBADEFFXXX")
	setString(req, "country_code", "DE")
	if got := stringField(req, "iban"); got != "DE89370400440532013000" {
		t.Fatalf("iban field = %q, want the set value", got)
	}
	if got := stringField(req, "country_code"); got != "DE" {
		t.Fatalf("country_code field = %q", got)
	}

	del := newMessage("DeletePaymentAccountRequest")
	setString(del, "payment_account_id", "acct-1")
	if got := stringField(del, "payment_account_id"); got != "acct-1" {
		t.Fatalf("payment_account_id field = %q", got)
	}
}

func TestQuoteAndGuardedTakeDescriptor(t *testing.T) {
	for _, name := range []string{
		"QuoteTakeOfferRequest", "QuoteTakeOfferReply", "GuardedTakeOfferRequest",
	} {
		if msg := newMessage(name); msg == nil {
			t.Fatalf("descriptor missing message %s", name)
		}
	}
	quote := newMessage("QuoteTakeOfferReply")
	setUint64(quote, "trade_amount_sats", 1_000_000)
	setUint64(quote, "security_deposit_sats", 150_000)
	setUint64(quote, "taker_fee_sats", 5_000)
	setUint64(quote, "mining_fee_sats", 12_000)
	setUint64(quote, "total_to_pay_sats", 1_167_000)
	setInt64(quote, "volume_as_long", 5_000_000)
	setBool(quote, "is_buy_offer", true)
	got := takeOfferQuoteFromMessage(quote)
	if got.TradeAmountSats != 1_000_000 || got.TotalToPaySats != 1_167_000 || got.VolumeAsLong != 5_000_000 {
		t.Fatalf("quote decode = %+v", got)
	}
	if FiatAmountFromVolumeAsLong(got.VolumeAsLong) != 500 {
		t.Fatalf("fiat amount = %v", FiatAmountFromVolumeAsLong(got.VolumeAsLong))
	}
	guarded := newMessage("GuardedTakeOfferRequest")
	setString(guarded, "payment_account_id", "acct-1")
	setUint64(guarded, "amount", 1_000_000)
	setUint64(guarded, "max_wallet_debit_sats", 1_200_000)
	setInt64(guarded, "min_volume_as_long", 4_900_000)
	if stringField(guarded, "payment_account_id") != "acct-1" {
		t.Fatal("guarded payment_account_id was not set")
	}
}

func TestPaymentMethodLimitsAndTakeFailureReasonDescriptors(t *testing.T) {
	pm := newMessage("PaymentMethod")
	setString(pm, "id", "SEPA")
	setInt64(pm, "max_trade_period", 518_400_000)
	setInt64(pm, "max_trade_limit", 100_000_000)
	if got := int64Field(pm, "max_trade_period"); got != 518_400_000 {
		t.Fatalf("max_trade_period = %d, want 518400000", got)
	}
	if got := int64Field(pm, "max_trade_limit"); got != 100_000_000 {
		t.Fatalf("max_trade_limit = %d, want 100000000", got)
	}

	reply := newMessage("TakeOfferReply")
	reason := newMessage("AvailabilityResultWithDescription")
	setString(reason, "description", "Offer is no longer available")
	reply.Set(reply.Descriptor().Fields().ByName("failure_reason"), protoreflect.ValueOfMessage(reason.ProtoReflect()))
	if _, err := tradeFromTakeReply(reply); err == nil || !strings.Contains(err.Error(), "Offer is no longer available") {
		t.Fatalf("tradeFromTakeReply failure_reason err = %v", err)
	}
}
