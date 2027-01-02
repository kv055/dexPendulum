package dexconnections

import (
	"context"
	"errors"
	"strings"
	"testing"

	"commons/peach"
	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
)

type fakeStore struct {
	methods   []db.LinkedPaymentMethod
	bisq      []db.BisqPaymentAccountMapping
	hodlhodl  []db.HodlHodlInstructionMapping
	templates []db.ActiveChatTemplate
	upserted  *db.HodlHodlInstructionMapping
	payouts   map[string]*peach.AccountPayoutInfo
}

func (f *fakeStore) ListLinkedPaymentMethods(context.Context) ([]db.LinkedPaymentMethod, error) {
	return f.methods, nil
}
func (f *fakeStore) ListBisqPaymentAccountMappings(context.Context) ([]db.BisqPaymentAccountMapping, error) {
	return f.bisq, nil
}
func (f *fakeStore) ListHodlHodlInstructionMappings(context.Context) ([]db.HodlHodlInstructionMapping, error) {
	return f.hodlhodl, nil
}
func (f *fakeStore) ListActiveBidChatTemplates(context.Context) ([]db.ActiveChatTemplate, error) {
	return f.templates, nil
}
func (f *fakeStore) GetBisqPaymentAccountMapping(_ context.Context, method, currency string) (*db.BisqPaymentAccountMapping, error) {
	for i := range f.bisq {
		if strings.EqualFold(f.bisq[i].PaymentMethodName, method) && strings.EqualFold(f.bisq[i].Currency, currency) {
			return &f.bisq[i], nil
		}
	}
	return nil, nil
}
func (f *fakeStore) GetHodlHodlInstructionMapping(_ context.Context, method string) (*db.HodlHodlInstructionMapping, error) {
	for i := range f.hodlhodl {
		if strings.EqualFold(f.hodlhodl[i].PaymentMethodName, method) {
			return &f.hodlhodl[i], nil
		}
	}
	return nil, nil
}
func (f *fakeStore) UpsertHodlHodlInstructionMapping(_ context.Context, m db.HodlHodlInstructionMapping) (*db.HodlHodlInstructionMapping, error) {
	f.upserted = &m
	return &m, nil
}
func (f *fakeStore) GetPeachAccountPayoutInfo(_ context.Context, method, _ string) (*peach.AccountPayoutInfo, error) {
	if f.payouts == nil {
		return nil, nil
	}
	return f.payouts[strings.ToLower(method)], nil
}

func configuredPeachFactory(t *testing.T) PeachFactory {
	t.Helper()
	id, err := peach.NewIdentityFromMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", peach.IdentityOptions{Network: peach.NetworkRegtest})
	if err != nil {
		t.Fatal(err)
	}
	client := peach.NewClient(id, peach.ClientConfig{})
	return func(context.Context) (*peach.Client, error) { return client, nil }
}

type fakeBisq struct {
	accounts []bisq.PaymentAccount
	err      error
}

func (f fakeBisq) GetPaymentAccounts(context.Context) ([]bisq.PaymentAccount, error) {
	return f.accounts, f.err
}

// hhCatalog mirrors entries of HodlHodl's public payment method list.
var hhCatalog = []hodlhodl.PaymentMethod{
	{ID: "52", Type: "Online payment system", Name: "Revolut"},
	{ID: "11338", Type: "Online payment system", Name: "M-PESA (Revolut)"},
	{ID: "4", Type: "Bank wire", Name: "SEPA (EU) bank transfer"},
}

type fakeHodlHodl struct {
	instructions []hodlhodl.PaymentMethodInstruction
	created      *hodlhodl.PaymentMethodInstruction
}

func (f *fakeHodlHodl) GetMyPaymentMethodInstructions(context.Context) ([]hodlhodl.PaymentMethodInstruction, error) {
	return append([]hodlhodl.PaymentMethodInstruction(nil), f.instructions...), nil
}

func (f *fakeHodlHodl) ListPaymentMethods(context.Context) ([]hodlhodl.PaymentMethod, error) {
	return hhCatalog, nil
}

func (f *fakeHodlHodl) CreatePaymentMethodInstruction(_ context.Context, methodID, name, details string) (*hodlhodl.PaymentMethodInstruction, error) {
	f.created = &hodlhodl.PaymentMethodInstruction{ID: "pmi-new", PaymentMethodID: methodID, Name: name, Details: details}
	return f.created, nil
}

// hodlhodlFactory returns instructions the way HodlHodl does: with only a
// payment_method_id, never a method name.
func hodlhodlFactory(instructions ...hodlhodl.PaymentMethodInstruction) HodlHodlFactory {
	fake := &fakeHodlHodl{instructions: instructions}
	return func(context.Context) (HodlHodlInstructions, error) { return fake, nil }
}

func noHodlHodlKey(context.Context) (HodlHodlInstructions, error) {
	return nil, errors.New("no active HodlHodl API credentials configured")
}

var revolut = db.LinkedPaymentMethod{ID: 12, Name: "Revolut", AccountID: 50, AccountProvider: "Revolut", Sources: []string{"bisq", "robosats", "hodlhodl"}, Currencies: []string{"EUR", "USD"}}

func venueByDex(t *testing.T, method MethodConnections, dex string) VenueConnection {
	t.Helper()
	for _, venue := range method.Venues {
		if venue.Dex == dex {
			return venue
		}
	}
	t.Fatalf("venue %s missing", dex)
	return VenueConnection{}
}

func TestMethodMatches(t *testing.T) {
	cases := []struct {
		catalog, venue string
		want           bool
	}{
		{"Revolut", "REVOLUT", true},
		{"Wise", "TRANSFERWISE", true},
		{"SEPA", "SEPA", true},
		{"Revolut", "TRANSFERWISE", false},
		{"Wise", "", false},
		{"SEPA", "SEPA (EU) bank transfer", true},
		{"Revolut", "M-PESA (Revolut)", false},
	}
	for _, tc := range cases {
		if got := MethodMatches(tc.catalog, tc.venue); got != tc.want {
			t.Errorf("MethodMatches(%q, %q) = %v, want %v", tc.catalog, tc.venue, got, tc.want)
		}
	}
}

func TestReportUnlinkedBisqAccountIsCandidateNotConnected(t *testing.T) {
	store := &fakeStore{methods: []db.LinkedPaymentMethod{revolut}}
	svc := New(store, fakeBisq{accounts: []bisq.PaymentAccount{
		{ID: "acc-rev", AccountName: "Revolut Revolut", PaymentMethodID: "REVOLUT", TradeCurrency: "EUR"},
		{ID: "acc-wise", AccountName: "Wise", PaymentMethodID: "TRANSFERWISE", TradeCurrency: "EUR"},
	}}, noHodlHodlKey)

	report, err := svc.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	venue := venueByDex(t, report.Methods[0], "bisq")
	if venue.Status != StatusMissing {
		t.Fatalf("bisq status = %s, want missing", venue.Status)
	}
	if len(venue.Bisq.Candidates) != 1 || venue.Bisq.Candidates[0].ID != "acc-rev" {
		t.Fatalf("candidates = %+v, want only the Revolut account", venue.Bisq.Candidates)
	}
	if hh := venueByDex(t, report.Methods[0], "hodlhodl"); hh.Status != StatusNeedsSetup {
		t.Fatalf("hodlhodl status = %s, want needs_setup without an API key", hh.Status)
	}
	if peach := venueByDex(t, report.Methods[0], "peachbitcoin"); peach.Status != StatusNeedsSetup {
		t.Fatalf("peach status = %s, want needs_setup without Peach seed", peach.Status)
	}
}

func TestReportStatuses(t *testing.T) {
	store := &fakeStore{
		methods: []db.LinkedPaymentMethod{revolut},
		bisq: []db.BisqPaymentAccountMapping{
			{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "EUR", BisqPaymentAccountID: "acc-rev"},
			{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "USD", BisqPaymentAccountID: "acc-rev"},
		},
		hodlhodl:  []db.HodlHodlInstructionMapping{{LocalAccountID: 50, PaymentMethodName: "Revolut", HodlHodlInstructionID: "pmi-1", HodlHodlInstructionName: "My Revolut"}},
		templates: []db.ActiveChatTemplate{{Exchange: "robosats", PaymentMethodName: "Revolut", Template: "Pay to @me"}},
	}
	svc := New(store, fakeBisq{accounts: []bisq.PaymentAccount{
		{ID: "acc-rev", AccountName: "Revolut Revolut", PaymentMethodID: "REVOLUT", TradeCurrency: "EUR"},
	}}, hodlhodlFactory(hodlhodl.PaymentMethodInstruction{ID: "pmi-1", Name: "My Revolut", PaymentMethodID: "52"}))

	report, err := svc.Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	method := report.Methods[0]
	bisqVenue := venueByDex(t, method, "bisq")
	if bisqVenue.Status != StatusConnected || !strings.Contains(bisqVenue.Summary, "EUR → Revolut Revolut") {
		t.Fatalf("bisq = %s %q, want connected EUR", bisqVenue.Status, bisqVenue.Summary)
	}
	var usd BisqLink
	for _, link := range bisqVenue.Bisq.Links {
		if link.Currency == "USD" {
			usd = link
		}
	}
	if usd.Valid || !strings.Contains(usd.Problem, "trades EUR") {
		t.Fatalf("USD link = %+v, want invalid currency mismatch", usd)
	}
	if v := venueByDex(t, method, "robosats"); v.Status != StatusConnected || v.Chat.Template != "Pay to @me" {
		t.Fatalf("robosats = %+v, want connected with template", v)
	}
	if v := venueByDex(t, method, "bisq2"); v.Status != StatusMissing || v.Offered {
		t.Fatalf("bisq2 = %+v, want missing and not offered", v)
	}
	if v := venueByDex(t, method, "hodlhodl"); v.Status != StatusConnected {
		t.Fatalf("hodlhodl = %+v, want connected", v)
	}
}

func TestReportBrokenAndUnreachable(t *testing.T) {
	store := &fakeStore{
		methods: []db.LinkedPaymentMethod{revolut},
		bisq:    []db.BisqPaymentAccountMapping{{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "EUR", BisqPaymentAccountID: "gone"}},
	}
	report, err := New(store, fakeBisq{}, noHodlHodlKey).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := venueByDex(t, report.Methods[0], "bisq"); v.Status != StatusBroken {
		t.Fatalf("bisq = %s, want broken for a deleted daemon account", v.Status)
	}

	report, err = New(store, fakeBisq{err: errors.New("connection refused")}, noHodlHodlKey).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := venueByDex(t, report.Methods[0], "bisq"); v.Status != StatusUnavailable {
		t.Fatalf("bisq = %s, want unavailable when the daemon is down", v.Status)
	}
	if report.Errors["bisq"] == "" {
		t.Fatal("expected a bisq venue error")
	}
}

func TestCheckConnection(t *testing.T) {
	store := &fakeStore{
		methods: []db.LinkedPaymentMethod{revolut},
		bisq:    []db.BisqPaymentAccountMapping{{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "EUR", BisqPaymentAccountID: "acc-rev"}},
	}
	daemon := fakeBisq{accounts: []bisq.PaymentAccount{{ID: "acc-rev", AccountName: "Revolut", PaymentMethodID: "REVOLUT", TradeCurrency: "EUR"}}}
	ctx := context.Background()

	if err := New(store, daemon, noHodlHodlKey).CheckConnection(ctx, "bisq", "Revolut", "EUR"); err != nil {
		t.Fatalf("bisq EUR: %v", err)
	}
	if err := New(store, daemon, noHodlHodlKey).CheckConnection(ctx, "bisq", "Revolut", "USD"); err == nil {
		t.Fatal("bisq USD passed without a USD link")
	}
	if err := New(store, daemon, noHodlHodlKey).CheckConnection(ctx, "hodlhodl", "Revolut", "EUR"); err == nil {
		t.Fatal("hodlhodl passed without a linked instruction")
	}
	store.hodlhodl = []db.HodlHodlInstructionMapping{{LocalAccountID: 50, PaymentMethodName: "Revolut", HodlHodlInstructionID: "pmi-1"}}
	svc := New(store, daemon, hodlhodlFactory(hodlhodl.PaymentMethodInstruction{ID: "pmi-1", PaymentMethodID: "52"}))
	if err := svc.CheckConnection(ctx, "hodlhodl", "Revolut", "EUR"); err != nil {
		t.Fatalf("hodlhodl: %v", err)
	}
	if err := svc.CheckConnection(ctx, "robosats", "Revolut", "EUR"); err != nil {
		t.Fatalf("chat venues are covered by the template check: %v", err)
	}
	if err := svc.CheckConnection(ctx, "peachbitcoin", "Revolut", "EUR"); err == nil {
		t.Fatal("peach passed without Peach seed configured")
	}
	svc.WithPeach(configuredPeachFactory(t))
	if err := svc.CheckConnection(ctx, "peachbitcoin", "Revolut", "EUR"); err == nil {
		t.Fatal("peach passed without linked payout info")
	}
	store.payouts = map[string]*peach.AccountPayoutInfo{
		"revolut": {Provider: "Revolut", PaymentTag: "@ada"},
	}
	if err := svc.CheckConnection(ctx, "peachbitcoin", "Revolut", "EUR"); err != nil {
		t.Fatalf("peach with valid Revolut payout info: %v", err)
	}
}

func TestLinkHodlHodlRejectsWrongMethod(t *testing.T) {
	store := &fakeStore{methods: []db.LinkedPaymentMethod{revolut}}
	svc := New(store, nil, hodlhodlFactory(
		hodlhodl.PaymentMethodInstruction{ID: "pmi-sepa", Name: "My SEPA", PaymentMethodID: "4"},
		hodlhodl.PaymentMethodInstruction{ID: "pmi-mpesa", Name: "M-PESA", PaymentMethodID: "11338"},
		hodlhodl.PaymentMethodInstruction{ID: "pmi-rev", Name: "My Revolut", PaymentMethodID: "52"},
	))
	if _, err := svc.LinkHodlHodl(context.Background(), store, revolut, "pmi-sepa"); err == nil {
		t.Fatal("linked a SEPA instruction to Revolut")
	}
	if _, err := svc.LinkHodlHodl(context.Background(), store, revolut, "pmi-mpesa"); err == nil {
		t.Fatal("linked an M-PESA (Revolut) instruction to Revolut")
	}
	if _, err := svc.LinkHodlHodl(context.Background(), store, revolut, "pmi-missing"); err == nil {
		t.Fatal("linked an instruction that doesn't exist")
	}
	if _, err := svc.LinkHodlHodl(context.Background(), store, revolut, "pmi-rev"); err != nil {
		t.Fatal(err)
	}
	if store.upserted == nil || store.upserted.HodlHodlPaymentMethodID != "52" || store.upserted.LocalAccountID != 50 {
		t.Fatalf("upserted = %+v", store.upserted)
	}
}

func TestHodlHodlInstructionNamesResolveFromCatalog(t *testing.T) {
	store := &fakeStore{methods: []db.LinkedPaymentMethod{revolut}}
	report, err := New(store, nil, hodlhodlFactory(
		hodlhodl.PaymentMethodInstruction{ID: "pmi-rev", Name: "Mine", PaymentMethodID: "52"},
		hodlhodl.PaymentMethodInstruction{ID: "pmi-gone", Name: "Old", PaymentMethodID: "999"},
	)).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hh := venueByDex(t, report.Methods[0], "hodlhodl").HodlHodl
	if len(hh.MethodOptions) != 1 || hh.MethodOptions[0].ID != "52" {
		t.Fatalf("method options = %+v, want only HodlHodl's Revolut", hh.MethodOptions)
	}
	if hh.Candidates[0].ID != "pmi-rev" || !hh.Candidates[0].Matches || hh.Candidates[0].PaymentMethodName != "Revolut" {
		t.Fatalf("candidates = %+v", hh.Candidates)
	}
	if hh.Candidates[1].Matches {
		t.Fatal("an instruction with an unknown method was offered as a match")
	}
}

func TestCreateHodlHodlInstruction(t *testing.T) {
	store := &fakeStore{methods: []db.LinkedPaymentMethod{revolut}}
	fake := &fakeHodlHodl{}
	svc := New(store, nil, func(context.Context) (HodlHodlInstructions, error) { return fake, nil })
	ctx := context.Background()
	for name, args := range map[string][3]string{
		"wrong method": {"11338", "Mine", "pay @me"},
		"unknown":      {"777", "Mine", "pay @me"},
		"no details":   {"52", "Mine", " "},
		"long name":    {"52", strings.Repeat("x", 41), "pay @me"},
	} {
		if _, err := svc.CreateHodlHodlInstruction(ctx, store, revolut, args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: created, want error", name)
		}
	}
	if fake.created != nil {
		t.Fatal("an invalid instruction reached HodlHodl")
	}
	row, err := svc.CreateHodlHodlInstruction(ctx, store, revolut, "52", "Revolut payouts", "Revolut @me")
	if err != nil {
		t.Fatal(err)
	}
	if fake.created == nil || fake.created.PaymentMethodID != "52" || row.HodlHodlInstructionID != "pmi-new" || row.LocalAccountID != 50 {
		t.Fatalf("created=%+v row=%+v", fake.created, row)
	}
}
