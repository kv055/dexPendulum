package db

import (
	"context"
	"os"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Runs the DEX-connection queries against a database that has the full,
// migrated schema (real enums and array types). Everything happens in a
// transaction that is rolled back.
func TestDexConnectionQueriesAgainstMigratedSchema(t *testing.T) {
	dsn := os.Getenv("DEX_CONNECTIONS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set DEX_CONNECTIONS_TEST_DATABASE_URL to a disposable, fully migrated PostgreSQL database")
	}
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	tx := database.Begin()
	t.Cleanup(func() { tx.Rollback() })
	ctx := context.Background()

	var accountID, inactiveAccountID int64
	if err := tx.Raw(`INSERT INTO accounts (provider, category, is_active) VALUES ('Revolut', 'Fiat Transmitter', true) RETURNING id`).Scan(&accountID).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Raw(`INSERT INTO accounts (provider, category, is_active) VALUES ('WISE', 'Fiat Transmitter', false) RETURNING id`).Scan(&inactiveAccountID).Error; err != nil {
		t.Fatal(err)
	}
	var methodID int64
	if err := tx.Raw(`INSERT INTO payment_methods (name, category, account_id, is_active, sources, currencies)
		VALUES ('ZZ Revolut Test', 'Fiat Transmitter', ?, true, '{bisq,hodlhodl}', '{EUR,USD}') RETURNING id`, accountID).Scan(&methodID).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Exec(`INSERT INTO payment_methods (name, category, account_id, is_active) VALUES ('ZZ Wise Test', 'Fiat Transmitter', ?, true)`, inactiveAccountID).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Exec(`INSERT INTO payment_method_chat_templates (exchange, payment_method_id, trade_direction, template, is_active)
		VALUES ('robosats', ?, 'bid', 'Pay here', true), ('bisq2', ?, 'ask', 'ask side', true), ('mostro', ?, 'bid', '   ', true)`,
		methodID, methodID, methodID).Error; err != nil {
		t.Fatal(err)
	}
	repo := NewTransactionRepository(tx)

	methods, err := repo.ListLinkedPaymentMethods(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found *LinkedPaymentMethod
	for i := range methods {
		if methods[i].Name == "ZZ Wise Test" {
			t.Fatal("a method linked to an inactive account was listed")
		}
		if methods[i].Name == "ZZ Revolut Test" {
			found = &methods[i]
		}
	}
	if found == nil || found.AccountID != accountID || found.AccountProvider != "Revolut" ||
		len(found.Sources) != 2 || found.Sources[1] != "hodlhodl" || len(found.Currencies) != 2 {
		t.Fatalf("linked method = %+v", found)
	}

	templates, err := repo.ListActiveBidChatTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ours []ActiveChatTemplate
	for _, template := range templates {
		if template.PaymentMethodName == "ZZ Revolut Test" {
			ours = append(ours, template)
		}
	}
	if len(ours) != 1 || ours[0].Exchange != "robosats" || ours[0].Template != "Pay here" {
		t.Fatalf("templates = %+v, want only the non-blank bid robosats one", ours)
	}

	if _, err := repo.UpsertHodlHodlInstructionMapping(ctx, HodlHodlInstructionMapping{
		LocalAccountID: accountID, PaymentMethodName: "ZZ Revolut Test", HodlHodlInstructionID: "pmi-1", HodlHodlInstructionName: "first",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.UpsertHodlHodlInstructionMapping(ctx, HodlHodlInstructionMapping{
		LocalAccountID: accountID, PaymentMethodName: "ZZ Revolut Test", HodlHodlInstructionID: "pmi-2",
		HodlHodlPaymentMethodID: "pm-r", HodlHodlInstructionName: "second",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.HodlHodlInstructionID != "pmi-2" || got.HodlHodlInstructionName != "second" {
		t.Fatalf("upsert did not replace the instruction: %+v", got)
	}
	lookup, err := repo.GetHodlHodlInstructionMapping(ctx, "zz revolut test")
	if err != nil || lookup == nil || lookup.HodlHodlInstructionID != "pmi-2" {
		t.Fatalf("lookup = %+v, %v", lookup, err)
	}
	all, err := repo.ListHodlHodlInstructionMappings(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("list = %+v, %v", all, err)
	}
}
