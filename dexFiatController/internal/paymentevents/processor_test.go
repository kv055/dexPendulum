package paymentevents

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestMatcherScopesProviderChannelAndTimestamp(t *testing.T) {
	now := time.Now().UTC()
	candidates := []Candidate{
		{ID: 1, FiatAmount: 10, FiatCurrency: "EUR", AccountID: 1, AccountProvider: "WISE", NotificationChannels: []string{"push"}, PendingSince: now.Add(-time.Minute), CounterpartyPaymentInfo: []byte(`{"holder_name":"Jane Doe"}`)},
		{ID: 2, FiatAmount: 10, FiatCurrency: "EUR", AccountID: 2, AccountProvider: "PayPal", NotificationChannels: []string{"email"}, PendingSince: now.Add(-time.Minute)},
	}
	event := PaymentEvent{Source: SourceEmail, Provider: "WISE", Sender: "Jane Doe", AmountMinor: 1000, Currency: "EUR", ProviderTimestamp: now}
	candidate, ambiguous := NewMatcher().Match(event, candidates, now)
	if candidate != nil || len(ambiguous) != 0 {
		t.Fatalf("unselected/wrong-provider event matched: %v %v", candidate, ambiguous)
	}
	candidates[0].NotificationChannels = []string{SourceEmail}
	candidate, _ = NewMatcher().Match(event, candidates, now)
	if candidate == nil || candidate.ID != 1 {
		t.Fatalf("selected Wise email did not match: %v", candidate)
	}
	event.ProviderTimestamp = candidates[0].PendingSince.Add(-3 * time.Minute)
	candidate, _ = NewMatcher().Match(event, candidates, now)
	if candidate != nil {
		t.Fatalf("stale event matched: %v", candidate)
	}
}

func TestMatcherSingleCandidateRequiresSenderEvidence(t *testing.T) {
	now := time.Now().UTC()
	candidate := Candidate{ID: 1, FiatAmount: 10, FiatCurrency: "EUR", AccountID: 1, AccountProvider: "WISE", NotificationChannels: []string{SourceEmail}, PendingSince: now.Add(-time.Minute), CounterpartyPaymentInfo: []byte(`{"holder_name":"Jane Doe"}`)}
	unrelated := PaymentEvent{Source: SourceEmail, Provider: "WISE", Sender: "Mallory Unrelated", AmountMinor: 1000, Currency: "EUR", ProviderTimestamp: now}
	matched, ambiguous := NewMatcher().Match(unrelated, []Candidate{candidate}, now)
	if matched != nil {
		t.Fatalf("unrelated sender auto-matched single candidate: %v", matched)
	}
	if len(ambiguous) != 1 {
		t.Fatalf("unrelated sender should be ambiguous for operator pick, got %v", ambiguous)
	}
	missing := PaymentEvent{Source: SourceEmail, Provider: "WISE", AmountMinor: 1000, Currency: "EUR", ProviderTimestamp: now}
	matched, ambiguous = NewMatcher().Match(missing, []Candidate{candidate}, now)
	if matched != nil {
		t.Fatalf("missing sender auto-matched single candidate: %v", matched)
	}
	if len(ambiguous) != 1 {
		t.Fatalf("missing sender should be ambiguous for operator pick, got %v", ambiguous)
	}
	legit := PaymentEvent{Source: SourceEmail, Provider: "WISE", Sender: "Jane Doe", AmountMinor: 1000, Currency: "EUR", ProviderTimestamp: now}
	matched, _ = NewMatcher().Match(legit, []Candidate{candidate}, now)
	if matched == nil || matched.ID != 1 {
		t.Fatalf("matching sender did not match: %v", matched)
	}
}

func TestAllChannelsPresent(t *testing.T) {
	if !AllChannelsPresent([]string{SourceEmail, SourcePush}, []string{SourcePush, SourceEmail}) {
		t.Fatal("both channels should satisfy gate in either order")
	}
	if AllChannelsPresent([]string{SourceEmail, SourcePush}, []string{SourcePush}) {
		t.Fatal("missing email should not satisfy gate")
	}
	if AllChannelsPresent(nil, nil) {
		t.Fatal("empty channel selection must fail closed")
	}
}

func TestEventStoreChannelGateIntegration(t *testing.T) {
	dsn := os.Getenv("PUSHPUSH_TEST_DB")
	if dsn == "" {
		t.Skip("set PUSHPUSH_TEST_DB to run the Postgres integration test")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eventStore, err := NewEventStore(db)
	if err != nil {
		t.Fatal(err)
	}
	releaser := &recordingReleaser{}
	processor := NewProcessor(eventStore, releaser)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	method := fmt.Sprintf("Wise Test %d", suffix)

	var accountID int64
	err = db.QueryRowContext(ctx, `
		INSERT INTO accounts (provider, category, notification_channels)
		VALUES ('WISE', NULL, ARRAY['push','email']::notification_channel[])
		RETURNING id
	`).Scan(&accountID)
	if err != nil {
		t.Fatal(err)
	}
	var methodID, transactionID int64
	err = db.QueryRowContext(ctx, `
		INSERT INTO payment_methods (name, category, account_id, is_active)
		VALUES ($1, 'Fiat Transmitter', $2, TRUE)
		RETURNING id
	`, method, accountID).Scan(&methodID)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRowContext(ctx, `
		INSERT INTO transactions
		    (direction, fiat_amount, fiat_currency, payment_method, status, transaction_complete, counterparty_payment_info,dex_offer_creation)
		VALUES ('bid', 12.34, 'EUR', $1, $2, FALSE, '{"holder_name":"Jane Doe"}'::jsonb,jsonb_build_object('tradeflow_order',jsonb_build_object('fiat_account_id',$3::bigint)))
		RETURNING id
	`, method, "DexPositionTaken", accountID).Scan(&transactionID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM fiat_payment_confirmation_requests WHERE transaction_id=$1`, transactionID)
		_, _ = db.ExecContext(ctx, `DELETE FROM fiat_transaction_confirmations WHERE transaction_id=$1`, transactionID)
		_, _ = db.ExecContext(ctx, `DELETE FROM fiat_payment_events WHERE matched_transaction_id=$1 OR account_id=$2`, transactionID, accountID)
		_, _ = db.ExecContext(ctx, `DELETE FROM transactions WHERE id=$1`, transactionID)
		_, _ = db.ExecContext(ctx, `DELETE FROM payment_methods WHERE id=$1`, methodID)
		_, _ = db.ExecContext(ctx, `DELETE FROM accounts WHERE id=$1`, accountID)
	}()

	makeEvent := func(source string) (PaymentEvent, int64) {
		event := PaymentEvent{
			Source: source, Provider: "WISE", AccountID: &accountID,
			Sender:        "Jane Doe",
			SourceEventID: fmt.Sprintf("%s-%d", source, suffix),
			AmountMinor:   1234, Currency: "EUR",
			ProviderTimestamp: time.Now(), ReceivedTimestamp: time.Now(),
			RawMessageHash: fmt.Sprintf("%064d", suffix),
		}
		id, duplicate, insertErr := eventStore.Insert(ctx, event, "parsed")
		if insertErr != nil || duplicate {
			t.Fatalf("insert %s event: id=%d duplicate=%v err=%v", source, id, duplicate, insertErr)
		}
		return event, id
	}
	push, pushID := makeEvent(SourcePush)
	// Exercise ListPending + Matcher against the real PostgreSQL enum schema.
	matchedPush, ambiguousPush, _, err := processor.Match(ctx, push, time.Now())
	if err != nil {
		t.Fatalf("Match(push) failed on Postgres schema: %v", err)
	}
	if matchedPush == nil || matchedPush.ID != uint(transactionID) || len(ambiguousPush) != 0 {
		t.Fatalf("Match(push) = (%+v, %+v), want tx %d", matchedPush, ambiguousPush, transactionID)
	}
	if _, err := db.ExecContext(ctx, `UPDATE transactions SET dex_offer_creation=jsonb_set(dex_offer_creation,'{tradeflow_order,fiat_account_id}','-1') WHERE id=$1`, transactionID); err != nil {
		t.Fatal(err)
	}
	if _, err := processor.Complete(ctx, push, pushID, *matchedPush); err == nil {
		t.Fatal("confirmed payment on a different account")
	}
	if _, err := db.ExecContext(ctx, `UPDATE transactions SET dex_offer_creation=jsonb_set(dex_offer_creation,'{tradeflow_order,fiat_account_id}',to_jsonb($2::bigint)) WHERE id=$1`, transactionID, accountID); err != nil {
		t.Fatal(err)
	}
	first, err := processor.Complete(ctx, push, pushID, *matchedPush)
	if err != nil {
		t.Fatal(err)
	}
	if first.State != CompletionWaiting || first.Ready || first.Advanced {
		t.Fatalf("push alone bypassed email gate: %+v", first)
	}
	email, emailID := makeEvent(SourceEmail)
	matchedEmail, _, _, err := processor.Match(ctx, email, time.Now())
	if err != nil {
		t.Fatalf("Match(email) failed on Postgres schema: %v", err)
	}
	if matchedEmail == nil || matchedEmail.ID != uint(transactionID) {
		t.Fatalf("Match(email) = %+v, want tx %d", matchedEmail, transactionID)
	}
	second, err := processor.Complete(ctx, email, emailID, *matchedEmail)
	if err != nil {
		t.Fatal(err)
	}
	if second.State != CompletionManual || !second.ManualRequired || second.Request == nil {
		t.Fatalf("agreeing channels auto-released without operator verification: %+v", second)
	}
	if second.Request.Reason != ConfirmationReasonOperatorVerification {
		t.Fatalf("release gate reason = %q, want %q", second.Request.Reason, ConfirmationReasonOperatorVerification)
	}
	if len(releaser.transactionIDs) != 0 {
		t.Fatalf("release before operator approval: %v", releaser.transactionIDs)
	}
	// A pending operator request cannot bless stale transaction data or a
	// changed event, even if the original automatic match succeeded.
	for _, pair := range [][2]string{
		{"UPDATE transactions SET fiat_amount=19.99 WHERE id=$1", "UPDATE transactions SET fiat_amount=12.34 WHERE id=$1"},
		{"UPDATE fiat_payment_events SET amount_minor=9999 WHERE matched_transaction_id=$1 AND source='push'", "UPDATE fiat_payment_events SET amount_minor=1234 WHERE matched_transaction_id=$1 AND source='push'"},
		{"UPDATE fiat_payment_events SET currency=NULL WHERE matched_transaction_id=$1 AND source='email'", "UPDATE fiat_payment_events SET currency='EUR' WHERE matched_transaction_id=$1 AND source='email'"},
	} {
		if _, err := db.ExecContext(ctx, pair[0], transactionID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := processor.DecideConfirmation(ctx, second.Request.ID, "", true); err == nil || len(releaser.transactionIDs) != 0 {
			t.Fatalf("invalid payment advanced after %s", pair[0])
		}
		if _, err := db.ExecContext(ctx, pair[1], transactionID); err != nil {
			t.Fatal(err)
		}
	}
	approved, _, err := processor.DecideConfirmation(ctx, second.Request.ID, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if approved.State != CompletionReleased || !approved.Ready || !approved.Advanced {
		t.Fatalf("approved release did not advance: %+v", approved)
	}
	if len(releaser.transactionIDs) != 1 || releaser.transactionIDs[0] != uint(transactionID) {
		t.Fatalf("release calls = %v", releaser.transactionIDs)
	}
	var status, evidenceRaw string
	if err := db.QueryRowContext(ctx, `SELECT status, COALESCE(dex_fiat_arrival::text, '') FROM transactions WHERE id=$1`, transactionID).Scan(&status, &evidenceRaw); err != nil {
		t.Fatal(err)
	}
	if status != "DexFiatHasArrived" {
		t.Fatalf("status = %q", status)
	}
	if evidenceRaw == "" {
		t.Fatal("expected durable dex_fiat_arrival evidence to be written")
	}
	var parsedEvidence struct {
		AccountID         int64    `json:"account_id"`
		AccountProvider   string   `json:"account_provider"`
		PaymentEventID    int64    `json:"payment_event_id"`
		ApprovalID        int64    `json:"approval_request_id"`
		RequiredChannels  []string `json:"required_channels"`
		ConfirmedChannels []string `json:"confirmed_channels"`
		MatchedTx         struct {
			ID            uint   `json:"id"`
			PaymentMethod string `json:"payment_method"`
		} `json:"matched_tx"`
	}
	if err := json.Unmarshal([]byte(evidenceRaw), &parsedEvidence); err != nil {
		t.Fatalf("unmarshal dex_fiat_arrival: %v (%s)", err, evidenceRaw)
	}
	if parsedEvidence.AccountID != accountID || parsedEvidence.AccountProvider != "WISE" || parsedEvidence.PaymentEventID != emailID || parsedEvidence.ApprovalID != second.Request.ID ||
		parsedEvidence.MatchedTx.ID != uint(transactionID) || parsedEvidence.MatchedTx.PaymentMethod != method ||
		!AllChannelsPresent(parsedEvidence.RequiredChannels, parsedEvidence.ConfirmedChannels) {
		t.Fatalf("unexpected dex_fiat_arrival payload: %+v (%s)", parsedEvidence, evidenceRaw)
	}
	if _, duplicate, err := eventStore.Insert(ctx, email, "parsed"); err != nil || !duplicate {
		t.Fatalf("email deduplication: duplicate=%v err=%v", duplicate, err)
	}
}

type recordingReleaser struct {
	transactionIDs []uint
}

func (r *recordingReleaser) Release(_ context.Context, transactionID uint) error {
	r.transactionIDs = append(r.transactionIDs, transactionID)
	return nil
}

type flakyReleaser struct {
	failures int
	calls    int
}

func (r *flakyReleaser) Release(context.Context, uint) error {
	r.calls++
	if r.calls <= r.failures {
		return fmt.Errorf("send release request: connection refused")
	}
	return nil
}

func TestReleaseRetriesTransientFailures(t *testing.T) {
	releaser := &flakyReleaser{failures: 2}
	processor := NewProcessor(nil, releaser)
	processor.releaseBackoff = time.Millisecond
	if err := processor.releaseWithRetry(context.Background(), 7); err != nil {
		t.Fatalf("release after two failures: %v", err)
	}
	if releaser.calls != 3 {
		t.Fatalf("release calls = %d, want 3", releaser.calls)
	}
}

func TestReleaseGivesUpAfterThreeAttempts(t *testing.T) {
	releaser := &flakyReleaser{failures: 10}
	processor := NewProcessor(nil, releaser)
	processor.releaseBackoff = time.Millisecond
	err := processor.releaseWithRetry(context.Background(), 7)
	if err == nil {
		t.Fatal("expected an error after every attempt failed")
	}
	if releaser.calls != 3 {
		t.Fatalf("release calls = %d, want 3", releaser.calls)
	}
}

func TestReleaseRetryStopsOnCancel(t *testing.T) {
	releaser := &flakyReleaser{failures: 10}
	processor := NewProcessor(nil, releaser)
	processor.releaseBackoff = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := processor.releaseWithRetry(ctx, 7); err == nil {
		t.Fatal("expected an error on cancelled context")
	}
	if releaser.calls != 1 {
		t.Fatalf("release calls = %d, want 1", releaser.calls)
	}
}
