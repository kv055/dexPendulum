package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"dexTakerController/internal/db"
	"dexTakerController/internal/dexconnections"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
)

type connectionStore struct{}

func (connectionStore) ListLinkedPaymentMethods(context.Context) ([]db.LinkedPaymentMethod, error) {
	return []db.LinkedPaymentMethod{
		{ID: 12, Name: "Revolut", Category: "Fiat Transmitter", AccountID: 50, AccountProvider: "Revolut", Sources: []string{"bisq"}, Currencies: []string{"EUR"}},
		{ID: 13, Name: "Wise", Category: "Fiat Transmitter", AccountID: 55, AccountProvider: "WISE"},
	}, nil
}
func (connectionStore) ListBisqPaymentAccountMappings(context.Context) ([]db.BisqPaymentAccountMapping, error) {
	return []db.BisqPaymentAccountMapping{
		{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "EUR", BisqPaymentAccountID: "acc-rev"},
		{LocalAccountID: 50, PaymentMethodName: "Revolut", Currency: "USD", BisqPaymentAccountID: "gone"},
	}, nil
}
func (connectionStore) ListHodlHodlInstructionMappings(context.Context) ([]db.HodlHodlInstructionMapping, error) {
	return []db.HodlHodlInstructionMapping{{LocalAccountID: 50, PaymentMethodName: "Revolut", HodlHodlInstructionID: "pmi-1", HodlHodlInstructionName: "Mine"}}, nil
}
func (connectionStore) ListActiveBidChatTemplates(context.Context) ([]db.ActiveChatTemplate, error) {
	return []db.ActiveChatTemplate{{Exchange: "robosats", PaymentMethodName: "Revolut", Template: "Pay @me"}}, nil
}
func (connectionStore) GetBisqPaymentAccountMapping(context.Context, string, string) (*db.BisqPaymentAccountMapping, error) {
	return nil, nil
}
func (connectionStore) GetHodlHodlInstructionMapping(context.Context, string) (*db.HodlHodlInstructionMapping, error) {
	return nil, nil
}

type connectionBisq struct{ err error }

func (b connectionBisq) GetPaymentAccounts(context.Context) ([]bisq.PaymentAccount, error) {
	return []bisq.PaymentAccount{{ID: "acc-rev", AccountName: "Revolut Revolut", PaymentMethodID: "REVOLUT", TradeCurrency: "EUR"}}, b.err
}

type connectionHodlHodl struct{}

func (connectionHodlHodl) GetMyPaymentMethodInstructions(context.Context) ([]hodlhodl.PaymentMethodInstruction, error) {
	return []hodlhodl.PaymentMethodInstruction{{ID: "pmi-1", Name: "Mine", PaymentMethodID: "52"}}, nil
}

func (connectionHodlHodl) ListPaymentMethods(context.Context) ([]hodlhodl.PaymentMethod, error) {
	return []hodlhodl.PaymentMethod{{ID: "52", Type: "Online payment system", Name: "Revolut"}}, nil
}

func (connectionHodlHodl) CreatePaymentMethodInstruction(context.Context, string, string, string) (*hodlhodl.PaymentMethodInstruction, error) {
	return nil, nil
}

// The generated strict layer validates responses against the contract in
// production; a report with every optional section must pass it.
func TestOpenAPIDexConnectionsResponse(t *testing.T) {
	cases := map[string]*dexconnections.Service{
		"all venues reachable": dexconnections.New(connectionStore{}, connectionBisq{}, func(context.Context) (dexconnections.HodlHodlInstructions, error) {
			return connectionHodlHodl{}, nil
		}),
		"daemon down, no hodlhodl key": dexconnections.New(connectionStore{}, connectionBisq{err: errors.New("refused")}, func(context.Context) (dexconnections.HodlHodlInstructions, error) {
			return nil, errors.New("no key")
		}),
	}
	for name, svc := range cases {
		t.Run(name, func(t *testing.T) {
			s := (&Server{}).WithDexConnections(svc)
			mux := http.NewServeMux()
			s.registerRoutes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/payment-methods/dex-connections", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var report dexconnections.Report
			if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil || len(report.Methods) != 2 || len(report.Methods[0].Venues) != 6 {
				t.Fatalf("unexpected report: %s (%v)", rec.Body.String(), err)
			}
		})
	}
}

func TestDexConnectionsUnconfigured(t *testing.T) {
	mux := http.NewServeMux()
	(&Server{}).registerRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/payment-methods/dex-connections", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
