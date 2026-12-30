// Package dexconnections reports, for every payment method linked to one of
// our receiving accounts, whether each DEX knows which of our payout details
// to give the buyer. The same rules back the dashboard's "DEX connections"
// panel and the pre-trade check, so the panel never says "connected" while a
// trade would still be refused.
package dexconnections

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"commons/paymentmethods"
	"commons/peach"

	"dexTakerController/internal/db"
	"dexTakerController/internal/exchangeconnectors/dex/bisq"
	"dexTakerController/internal/exchangeconnectors/dex/hodlhodl"
)

// Venue connection states.
const (
	StatusConnected   = "connected"   // trading with this method can start
	StatusMissing     = "missing"     // nothing is connected yet
	StatusBroken      = "broken"      // a stored link no longer resolves
	StatusNeedsSetup  = "needs_setup" // the venue itself is not configured
	StatusUnavailable = "unavailable" // the venue could not be reached to verify
	StatusUnsupported = "unsupported" // we cannot take offers on this venue
)

// Store is the persistence the service reads.
type Store interface {
	ListLinkedPaymentMethods(ctx context.Context) ([]db.LinkedPaymentMethod, error)
	ListBisqPaymentAccountMappings(ctx context.Context) ([]db.BisqPaymentAccountMapping, error)
	ListHodlHodlInstructionMappings(ctx context.Context) ([]db.HodlHodlInstructionMapping, error)
	ListActiveBidChatTemplates(ctx context.Context) ([]db.ActiveChatTemplate, error)
	GetBisqPaymentAccountMapping(ctx context.Context, method, currency string) (*db.BisqPaymentAccountMapping, error)
	GetHodlHodlInstructionMapping(ctx context.Context, method string) (*db.HodlHodlInstructionMapping, error)
}

// BisqAccounts lists the payment accounts saved in the Bisq v1 daemon.
type BisqAccounts interface {
	GetPaymentAccounts(ctx context.Context) ([]bisq.PaymentAccount, error)
}

// HodlHodlInstructions lists the payment method instructions saved on HodlHodl.
type HodlHodlInstructions interface {
	GetMyPaymentMethodInstructions(ctx context.Context) ([]hodlhodl.PaymentMethodInstruction, error)
	ListPaymentMethods(ctx context.Context) ([]hodlhodl.PaymentMethod, error)
	CreatePaymentMethodInstruction(ctx context.Context, paymentMethodID, name, details string) (*hodlhodl.PaymentMethodInstruction, error)
}

// hodlhodlData is what one HodlHodl round trip yields.
type hodlhodlData struct {
	client       HodlHodlInstructions
	instructions []hodlhodl.PaymentMethodInstruction
	methods      []hodlhodl.PaymentMethod
}

// HodlHodlFactory returns a client built from the current credentials, or an
// error when no HodlHodl API key is configured.
type HodlHodlFactory func(ctx context.Context) (HodlHodlInstructions, error)

// PeachFactory reports whether a Peach trading identity is configured and ready.
type PeachFactory func(ctx context.Context) (*peach.Client, error)

// PeachPayoutStore resolves decrypted receiving-account payout details for a
// payment method so Peach connections can verify required fields (IBAN, handle,
// email, phone, etc.) without duplicating bank details.
type PeachPayoutStore interface {
	GetPeachAccountPayoutInfo(ctx context.Context, paymentMethodName, currency string) (*peach.AccountPayoutInfo, error)
}

// Service computes connection status.
type Service struct {
	store             Store
	bisq              BisqAccounts
	hodlhodl          HodlHodlFactory
	hodlhodlEscrowChk func() error
	peach             PeachFactory
}

// New creates a Service. bisq and hodlhodl may be nil when not configured.
func New(store Store, bisqAccounts BisqAccounts, hodlhodlFactory HodlHodlFactory) *Service {
	return &Service{store: store, bisq: bisqAccounts, hodlhodl: hodlhodlFactory}
}

// WithHodlHodlEscrowCheck attaches a pre-trade validator ensuring the local
// HodlHodl escrow seed and payment password are configured and decryptable
// before a trade commits CEX/escrow funds.
func (s *Service) WithHodlHodlEscrowCheck(fn func() error) *Service {
	if s != nil {
		s.hodlhodlEscrowChk = fn
	}
	return s
}

// WithPeach attaches the Peach Bitcoin client factory used to check Peach
// trading readiness and payment-method compatibility.
func (s *Service) WithPeach(factory PeachFactory) *Service {
	if s != nil {
		s.peach = factory
	}
	return s
}

// Venue describes one DEX in display order.
type venue struct {
	slug, label string
	kind        string // bisq, chat, hodlhodl, peach, unsupported
}

var venues = []venue{
	{"bisq", "Bisq", "bisq"},
	{"bisq2", "Bisq 2", "chat"},
	{"robosats", "RoboSats", "chat"},
	{"mostro", "Mostro", "chat"},
	{"hodlhodl", "HodlHodl", "hodlhodl"},
	{"peachbitcoin", "Peach", "peach"},
}

// Report is the full connection overview.
type Report struct {
	Methods []MethodConnections `json:"methods"`
	// Errors holds venue-level problems (unreachable daemon, missing API key).
	Errors map[string]string `json:"errors"`
}

// MethodConnections lists the venues for one linked payment method.
type MethodConnections struct {
	PaymentMethodID int64             `json:"payment_method_id"`
	Name            string            `json:"name"`
	Category        string            `json:"category"`
	AccountID       int64             `json:"account_id"`
	AccountProvider string            `json:"account_provider"`
	Currencies      []string          `json:"currencies"`
	Venues          []VenueConnection `json:"venues"`
}

// VenueConnection is one DEX's state for a payment method.
type VenueConnection struct {
	Dex     string `json:"dex"`
	Label   string `json:"label"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	// Offered reports whether this DEX's offers have listed the method.
	Offered  bool           `json:"offered"`
	Bisq     *BisqState     `json:"bisq,omitempty"`
	Chat     *ChatState     `json:"chat,omitempty"`
	HodlHodl *HodlHodlState `json:"hodlhodl,omitempty"`
}

// BisqState lists per-currency links and the daemon accounts that could be linked.
type BisqState struct {
	Links      []BisqLink    `json:"links"`
	Candidates []BisqAccount `json:"candidates"`
}

// BisqLink is one stored (method, currency) → daemon account link.
type BisqLink struct {
	Currency             string `json:"currency"`
	BisqPaymentAccountID string `json:"bisq_payment_account_id"`
	BisqAccountName      string `json:"bisq_account_name"`
	Valid                bool   `json:"valid"`
	Problem              string `json:"problem,omitempty"`
}

// BisqAccount is a daemon payment account.
type BisqAccount struct {
	ID              string `json:"id"`
	AccountName     string `json:"account_name"`
	PaymentMethodID string `json:"payment_method_id"`
	TradeCurrency   string `json:"trade_currency"`
}

// ChatState carries the bid-side chat template.
type ChatState struct {
	Template string `json:"template"`
}

// HodlHodlState carries the stored instruction link and the selectable instructions.
type HodlHodlState struct {
	Link       *HodlHodlLink         `json:"link,omitempty"`
	Candidates []HodlHodlInstruction `json:"candidates"`
	// MethodOptions are HodlHodl's payment methods that mean this catalog
	// method; a new instruction can be created for one of them.
	MethodOptions []HodlHodlMethod `json:"method_options"`
}

// HodlHodlMethod is one HodlHodl payment method.
type HodlHodlMethod struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// HodlHodlLink is the stored instruction for a method.
type HodlHodlLink struct {
	InstructionID   string `json:"instruction_id"`
	InstructionName string `json:"instruction_name"`
	Valid           bool   `json:"valid"`
	Problem         string `json:"problem,omitempty"`
}

// HodlHodlInstruction is a saved HodlHodl payment method instruction.
type HodlHodlInstruction struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	PaymentMethodID   string `json:"payment_method_id"`
	PaymentMethodName string `json:"payment_method_name"`
	Matches           bool   `json:"matches"`
}

// MethodMatches reports whether a venue's payment method label (a Bisq id such
// as "TRANSFERWISE" or a HodlHodl name) means the catalog method name.
func MethodMatches(catalogName, venueMethod string) bool {
	catalogName, venueMethod = strings.TrimSpace(catalogName), strings.TrimSpace(venueMethod)
	if catalogName == "" || venueMethod == "" {
		return false
	}
	if strings.EqualFold(catalogName, venueMethod) ||
		strings.EqualFold(catalogName, strings.ReplaceAll(venueMethod, "_", " ")) {
		return true
	}
	want := map[string]struct{}{strings.ToLower(catalogName): {}}
	for _, name := range paymentmethods.Canonicalize(catalogName) {
		want[strings.ToLower(name)] = struct{}{}
	}
	// Only the leading part names the method: "SEPA (EU) bank transfer" is
	// SEPA, but "M-PESA (Revolut)" is M-PESA, not Revolut.
	atoms := paymentmethods.Canonicalize(venueMethod)
	if len(atoms) == 0 {
		return false
	}
	_, ok := want[strings.ToLower(atoms[0])]
	return ok
}

// Report builds the connection overview for every linked payment method.
func (s *Service) Report(ctx context.Context) (*Report, error) {
	methods, err := s.store.ListLinkedPaymentMethods(ctx)
	if err != nil {
		return nil, err
	}
	bisqMappings, err := s.store.ListBisqPaymentAccountMappings(ctx)
	if err != nil {
		return nil, err
	}
	hhMappings, err := s.store.ListHodlHodlInstructionMappings(ctx)
	if err != nil {
		return nil, err
	}
	templates, err := s.store.ListActiveBidChatTemplates(ctx)
	if err != nil {
		return nil, err
	}
	report := &Report{Methods: make([]MethodConnections, 0, len(methods)), Errors: map[string]string{}}

	var bisqAccounts []bisq.PaymentAccount
	bisqErr := s.loadBisq(ctx, &bisqAccounts)
	if bisqErr != nil {
		report.Errors["bisq"] = bisqErr.Error()
	}
	hh, hhStatus, hhErr := s.loadHodlHodl(ctx)
	if hhErr != nil {
		report.Errors["hodlhodl"] = hhErr.Error()
	}
	peachStatus, peachErr := s.loadPeach(ctx)
	if peachErr != nil {
		report.Errors["peachbitcoin"] = peachErr.Error()
	}

	for _, method := range methods {
		entry := MethodConnections{
			PaymentMethodID: method.ID, Name: method.Name, Category: method.Category,
			AccountID: method.AccountID, AccountProvider: method.AccountProvider,
			Currencies: append([]string{}, method.Currencies...),
		}
		for _, v := range venues {
			conn := VenueConnection{Dex: v.slug, Label: v.label, Offered: containsFold(method.Sources, v.slug)}
			switch v.kind {
			case "bisq":
				bisqVenue(&conn, method, bisqMappings, bisqAccounts, bisqErr)
			case "chat":
				chatVenue(&conn, method, v.slug, templates)
			case "hodlhodl":
				hodlhodlVenue(&conn, method, hhMappings, hh, hhStatus, hhErr)
			case "peach":
				s.peachVenue(ctx, &conn, method, peachStatus, peachErr)
			default:
				conn.Status = StatusUnsupported
				conn.Summary = "Monitoring only: taking " + v.label + " offers isn't built yet."
			}
			entry.Venues = append(entry.Venues, conn)
		}
		report.Methods = append(report.Methods, entry)
	}
	return report, nil
}

func (s *Service) loadBisq(ctx context.Context, out *[]bisq.PaymentAccount) error {
	if s.bisq == nil {
		return fmt.Errorf("the Bisq daemon is not configured on this Taker Controller")
	}
	accounts, err := s.bisq.GetPaymentAccounts(ctx)
	if err != nil {
		return fmt.Errorf("couldn't read payment accounts from the Bisq daemon: %w", err)
	}
	*out = accounts
	return nil
}

// loadHodlHodl reads our saved instructions and HodlHodl's method catalog.
// Instructions only carry a payment_method_id, so their method name is filled
// in from the catalog. The status is the one to show when loading fails.
func (s *Service) loadHodlHodl(ctx context.Context) (hodlhodlData, string, error) {
	if s.hodlhodl == nil {
		return hodlhodlData{}, StatusNeedsSetup, fmt.Errorf("HodlHodl is not configured on this Taker Controller")
	}
	client, err := s.hodlhodl(ctx)
	if err != nil || client == nil {
		return hodlhodlData{}, StatusNeedsSetup, fmt.Errorf("no HodlHodl API key is saved; add one under Trading Accounts → HodlHodl")
	}
	instructions, err := client.GetMyPaymentMethodInstructions(ctx)
	if err != nil {
		return hodlhodlData{}, StatusUnavailable, fmt.Errorf("couldn't read payment instructions from HodlHodl: %w", err)
	}
	methods, err := client.ListPaymentMethods(ctx)
	if err != nil {
		return hodlhodlData{}, StatusUnavailable, fmt.Errorf("couldn't read HodlHodl's payment methods: %w", err)
	}
	byID := make(map[string]hodlhodl.PaymentMethod, len(methods))
	for _, method := range methods {
		byID[strings.TrimSpace(method.ID)] = method
	}
	for i := range instructions {
		if method, ok := byID[strings.TrimSpace(instructions[i].PaymentMethodID)]; ok {
			if instructions[i].PaymentMethodName == "" {
				instructions[i].PaymentMethodName = method.Name
			}
			if instructions[i].PaymentMethodType == "" {
				instructions[i].PaymentMethodType = method.Type
			}
		}
	}
	return hodlhodlData{client: client, instructions: instructions, methods: methods}, "", nil
}

func (s *Service) loadPeach(ctx context.Context) (string, error) {
	if s.peach == nil {
		return StatusNeedsSetup, fmt.Errorf("Peach Bitcoin is not configured on this Taker Controller")
	}
	client, err := s.peach(ctx)
	if err != nil || client == nil || client.Identity() == nil {
		return StatusNeedsSetup, fmt.Errorf("no Peach seed phrase is saved; add one under Trading Accounts → Peach Bitcoin (Seeds) or PEACH_MNEMONIC")
	}
	return "", nil
}

func (s *Service) peachVenue(ctx context.Context, conn *VenueConnection, method db.LinkedPaymentMethod, loadStatus string, loadErr error) {
	if loadErr != nil {
		conn.Status = loadStatus
		conn.Summary = loadErr.Error()
		return
	}
	peachMethods := peach.CatalogMethodToPeachMethods(method.Name)
	if len(peachMethods) == 0 {
		conn.Status = StatusMissing
		conn.Summary = fmt.Sprintf("%s has no Peach payment method mapping.", method.Name)
		return
	}
	payoutStore, ok := s.store.(PeachPayoutStore)
	if !ok {
		conn.Status = StatusConnected
		conn.Summary = fmt.Sprintf("Sends PGP-encrypted %s details from the linked %s account.", peachMethods[0], method.AccountProvider)
		return
	}
	info, err := payoutStore.GetPeachAccountPayoutInfo(ctx, method.Name, "")
	if err != nil {
		conn.Status = StatusUnavailable
		conn.Summary = fmt.Sprintf("Couldn't read linked account details: %v", err)
		return
	}
	if info == nil {
		conn.Status = StatusMissing
		conn.Summary = "Link an active receiving account to this payment method to trade on Peach."
		return
	}
	if _, err := peach.BuildPaymentDataFromAccount(peachMethods[0], *info); err != nil {
		conn.Status = StatusMissing
		conn.Summary = err.Error()
		return
	}
	conn.Status = StatusConnected
	conn.Summary = fmt.Sprintf("Sends PGP-encrypted %s payout details from the linked %s account.", peachMethods[0], method.AccountProvider)
}

func bisqVenue(conn *VenueConnection, method db.LinkedPaymentMethod, mappings []db.BisqPaymentAccountMapping, accounts []bisq.PaymentAccount, daemonErr error) {
	state := &BisqState{Links: []BisqLink{}, Candidates: []BisqAccount{}}
	conn.Bisq = state
	for _, account := range accounts {
		if MethodMatches(method.Name, account.PaymentMethodID) {
			state.Candidates = append(state.Candidates, BisqAccount{
				ID: account.ID, AccountName: account.AccountName,
				PaymentMethodID: account.PaymentMethodID, TradeCurrency: account.TradeCurrency,
			})
		}
	}
	for _, mapping := range mappings {
		if mapping.LocalAccountID != method.AccountID || !strings.EqualFold(mapping.PaymentMethodName, method.Name) {
			continue
		}
		link := BisqLink{Currency: strings.ToUpper(mapping.Currency), BisqPaymentAccountID: mapping.BisqPaymentAccountID}
		if daemonErr != nil {
			link.Problem = "Couldn't verify: the Bisq daemon is unreachable."
		} else if account, problem := ValidateBisqAccount(accounts, mapping.BisqPaymentAccountID, method.Name, mapping.Currency); problem != "" {
			link.Problem = problem
		} else {
			link.Valid = true
			link.BisqAccountName = account.AccountName
		}
		state.Links = append(state.Links, link)
	}
	sort.Slice(state.Links, func(i, j int) bool { return state.Links[i].Currency < state.Links[j].Currency })

	var valid []string
	for _, link := range state.Links {
		if link.Valid {
			valid = append(valid, fmt.Sprintf("%s → %s", link.Currency, link.BisqAccountName))
		}
	}
	switch {
	case len(valid) > 0:
		conn.Status = StatusConnected
		conn.Summary = strings.Join(valid, ", ")
	case len(state.Links) > 0 && daemonErr != nil:
		conn.Status = StatusUnavailable
		conn.Summary = "Linked, but the Bisq daemon can't be reached to verify the account."
	case len(state.Links) > 0:
		conn.Status = StatusBroken
		conn.Summary = state.Links[0].Problem
	case daemonErr != nil:
		conn.Status = StatusUnavailable
		conn.Summary = "The Bisq daemon can't be reached, so its payment accounts can't be listed."
	case len(state.Candidates) > 0:
		conn.Status = StatusMissing
		conn.Summary = "A matching Bisq payment account exists but isn't linked yet."
	default:
		conn.Status = StatusMissing
		conn.Summary = "No Bisq payment account for this method yet. Create one in the Bisq section."
	}
}

// ValidateBisqAccount checks that a linked daemon account still exists and
// trades the expected method and currency. It returns a plain-language problem.
func ValidateBisqAccount(accounts []bisq.PaymentAccount, id, method, currency string) (bisq.PaymentAccount, string) {
	id = strings.TrimSpace(id)
	for _, account := range accounts {
		if account.ID != id {
			continue
		}
		if account.PaymentMethodID != "" && !MethodMatches(method, account.PaymentMethodID) {
			return account, fmt.Sprintf("The linked Bisq account %q uses %s, not %s.", account.AccountName, account.PaymentMethodID, method)
		}
		if currency != "" && account.TradeCurrency != "" && !strings.EqualFold(account.TradeCurrency, currency) {
			return account, fmt.Sprintf("The linked Bisq account %q trades %s, not %s.", account.AccountName, account.TradeCurrency, strings.ToUpper(currency))
		}
		return account, ""
	}
	return bisq.PaymentAccount{}, "The linked Bisq payment account no longer exists in the Bisq daemon."
}

func chatVenue(conn *VenueConnection, method db.LinkedPaymentMethod, slug string, templates []db.ActiveChatTemplate) {
	conn.Chat = &ChatState{}
	for _, template := range templates {
		if strings.EqualFold(template.Exchange, slug) && strings.EqualFold(template.PaymentMethodName, method.Name) {
			conn.Chat.Template = template.Template
			break
		}
	}
	if strings.TrimSpace(conn.Chat.Template) == "" {
		conn.Status = StatusMissing
		conn.Summary = "No chat message with our payment details yet."
		return
	}
	conn.Status = StatusConnected
	conn.Summary = "Payment details are sent from the saved chat message."
}

func hodlhodlVenue(conn *VenueConnection, method db.LinkedPaymentMethod, mappings []db.HodlHodlInstructionMapping, hh hodlhodlData, loadStatus string, loadErr error) {
	instructions := hh.instructions
	state := &HodlHodlState{Candidates: []HodlHodlInstruction{}, MethodOptions: []HodlHodlMethod{}}
	conn.HodlHodl = state
	for _, option := range hh.methods {
		if MethodMatches(method.Name, option.Name) {
			state.MethodOptions = append(state.MethodOptions, HodlHodlMethod{ID: option.ID, Name: option.Name, Type: option.Type})
		}
	}
	for _, instruction := range instructions {
		state.Candidates = append(state.Candidates, HodlHodlInstruction{
			ID: instruction.ID, Name: instruction.Name,
			PaymentMethodID: instruction.PaymentMethodID, PaymentMethodName: instruction.PaymentMethodName,
			Matches: MethodMatches(method.Name, instruction.PaymentMethodName),
		})
	}
	sort.SliceStable(state.Candidates, func(i, j int) bool { return state.Candidates[i].Matches && !state.Candidates[j].Matches })
	for _, mapping := range mappings {
		if mapping.LocalAccountID == method.AccountID && strings.EqualFold(mapping.PaymentMethodName, method.Name) {
			state.Link = &HodlHodlLink{InstructionID: mapping.HodlHodlInstructionID, InstructionName: mapping.HodlHodlInstructionName}
			break
		}
	}
	if state.Link != nil {
		if loadErr != nil {
			state.Link.Problem = "Couldn't verify: " + loadErr.Error()
		} else if problem := validateInstruction(instructions, state.Link.InstructionID, method.Name); problem != "" {
			state.Link.Problem = problem
		} else {
			state.Link.Valid = true
		}
	}
	switch {
	case state.Link != nil && state.Link.Valid:
		conn.Status = StatusConnected
		conn.Summary = "Sends the HodlHodl instruction " + quoteName(state.Link.InstructionName) + "."
	case state.Link != nil && loadErr != nil:
		conn.Status = loadStatus
		conn.Summary = state.Link.Problem
	case state.Link != nil:
		conn.Status = StatusBroken
		conn.Summary = state.Link.Problem
	case loadErr != nil:
		conn.Status = loadStatus
		conn.Summary = loadErr.Error()
	default:
		conn.Status = StatusMissing
		conn.Summary = "No HodlHodl payment instruction is selected for this method."
	}
}

func validateInstruction(instructions []hodlhodl.PaymentMethodInstruction, id, method string) string {
	for _, instruction := range instructions {
		if instruction.ID != id {
			continue
		}
		if instruction.PaymentMethodName == "" {
			return fmt.Sprintf("The linked HodlHodl instruction %q uses a payment method HodlHodl no longer lists.", instruction.Name)
		}
		if !MethodMatches(method, instruction.PaymentMethodName) {
			return fmt.Sprintf("The linked HodlHodl instruction %q is for %s, not %s.", instruction.Name, instruction.PaymentMethodName, method)
		}
		return ""
	}
	return "The linked HodlHodl payment instruction no longer exists on HodlHodl."
}

// FindInstruction returns the saved instruction with the given id.
func FindInstruction(instructions []hodlhodl.PaymentMethodInstruction, id string) (hodlhodl.PaymentMethodInstruction, bool) {
	for _, instruction := range instructions {
		if instruction.ID == strings.TrimSpace(id) {
			return instruction, true
		}
	}
	return hodlhodl.PaymentMethodInstruction{}, false
}

// LinkHodlHodl validates and stores the instruction for a linked method.
func (s *Service) LinkHodlHodl(ctx context.Context, store HodlHodlInstructionStore, method db.LinkedPaymentMethod, instructionID string) (*db.HodlHodlInstructionMapping, error) {
	hh, _, err := s.loadHodlHodl(ctx)
	if err != nil {
		return nil, err
	}
	instructions := hh.instructions
	instruction, ok := FindInstruction(instructions, instructionID)
	if !ok {
		return nil, fmt.Errorf("that payment instruction doesn't exist on your HodlHodl account")
	}
	if problem := validateInstruction(instructions, instruction.ID, method.Name); problem != "" {
		return nil, fmt.Errorf("%s", problem)
	}
	return store.UpsertHodlHodlInstructionMapping(ctx, db.HodlHodlInstructionMapping{
		LocalAccountID: method.AccountID, PaymentMethodName: method.Name,
		HodlHodlInstructionID: instruction.ID, HodlHodlPaymentMethodID: instruction.PaymentMethodID,
		HodlHodlInstructionName: instruction.Name,
	})
}

// HodlHodlInstructionStore stores instruction links.
type HodlHodlInstructionStore interface {
	UpsertHodlHodlInstructionMapping(context.Context, db.HodlHodlInstructionMapping) (*db.HodlHodlInstructionMapping, error)
}

// CreateHodlHodlInstruction saves a new payout instruction on HodlHodl for
// the given HodlHodl payment method and links it to the catalog method.
func (s *Service) CreateHodlHodlInstruction(ctx context.Context, store HodlHodlInstructionStore, method db.LinkedPaymentMethod, hodlhodlMethodID, name, details string) (*db.HodlHodlInstructionMapping, error) {
	name, details = strings.TrimSpace(name), strings.TrimSpace(details)
	if name == "" || len([]rune(name)) > 40 {
		return nil, fmt.Errorf("the instruction name is required and HodlHodl allows at most 40 characters")
	}
	if details == "" {
		return nil, fmt.Errorf("enter the payment details the buyer should pay to")
	}
	hh, _, err := s.loadHodlHodl(ctx)
	if err != nil {
		return nil, err
	}
	var chosen *hodlhodl.PaymentMethod
	for i := range hh.methods {
		if strings.TrimSpace(hh.methods[i].ID) == strings.TrimSpace(hodlhodlMethodID) {
			chosen = &hh.methods[i]
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("HodlHodl doesn't list that payment method")
	}
	if !MethodMatches(method.Name, chosen.Name) {
		return nil, fmt.Errorf("HodlHodl's %q is not %s", chosen.Name, method.Name)
	}
	created, err := hh.client.CreatePaymentMethodInstruction(ctx, chosen.ID, name, details)
	if err != nil {
		return nil, fmt.Errorf("couldn't create the instruction on HodlHodl: %w", err)
	}
	return store.UpsertHodlHodlInstructionMapping(ctx, db.HodlHodlInstructionMapping{
		LocalAccountID: method.AccountID, PaymentMethodName: method.Name,
		HodlHodlInstructionID: created.ID, HodlHodlPaymentMethodID: chosen.ID,
		HodlHodlInstructionName: created.Name,
	})
}

// CheckConnection is the pre-trade gate: it fails when the DEX doesn't know
// which of our payout details to give the buyer for this method and currency.
// Chat venues are covered by the message-template check and pass here.
func (s *Service) CheckConnection(ctx context.Context, dex, method, currency string) error {
	switch db.DexPlatformFromSlug(dex) {
	case db.DexBisq:
		mapping, err := s.store.GetBisqPaymentAccountMapping(ctx, method, currency)
		if err != nil {
			return err
		}
		if mapping == nil {
			return fmt.Errorf("no Bisq payment account is linked to %s in %s; link one under Trading Accounts → %s → DEX connections", method, strings.ToUpper(currency), method)
		}
		var accounts []bisq.PaymentAccount
		if err := s.loadBisq(ctx, &accounts); err != nil {
			return err
		}
		if _, problem := ValidateBisqAccount(accounts, mapping.BisqPaymentAccountID, method, currency); problem != "" {
			return fmt.Errorf("%s", problem)
		}
	case db.DexHodlHodl:
		if s.hodlhodlEscrowChk != nil {
			if err := s.hodlhodlEscrowChk(); err != nil {
				return err
			}
		}
		mapping, err := s.store.GetHodlHodlInstructionMapping(ctx, method)
		if err != nil {
			return err
		}
		if mapping == nil {
			return fmt.Errorf("no HodlHodl payment instruction is linked to %s; link one under Trading Accounts → %s → DEX connections", method, method)
		}
		hh, _, err := s.loadHodlHodl(ctx)
		if err != nil {
			return err
		}
		if problem := validateInstruction(hh.instructions, mapping.HodlHodlInstructionID, method); problem != "" {
			return fmt.Errorf("%s", problem)
		}
	case db.DexPeachBitcoin:
		if _, err := s.loadPeach(ctx); err != nil {
			return err
		}
		peachMethods := peach.CatalogMethodToPeachMethods(method)
		if len(peachMethods) == 0 {
			return fmt.Errorf("%s is not mapped to a Peach payment method", method)
		}
		if payoutStore, ok := s.store.(PeachPayoutStore); ok {
			info, err := payoutStore.GetPeachAccountPayoutInfo(ctx, method, currency)
			if err != nil {
				return err
			}
			if info == nil {
				return fmt.Errorf("payment method %q is not linked to an active receiving account", method)
			}
			if _, err := peach.BuildPaymentDataFromAccount(peachMethods[0], *info); err != nil {
				return err
			}
		}
	}
	return nil
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

func quoteName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "(unnamed)"
	}
	return fmt.Sprintf("%q", name)
}

// ValidateBisqLink checks a proposed (method, currency) → daemon account link
// before it is stored.
func (s *Service) ValidateBisqLink(ctx context.Context, method, currency, accountID string) error {
	var accounts []bisq.PaymentAccount
	if err := s.loadBisq(ctx, &accounts); err != nil {
		return err
	}
	if _, problem := ValidateBisqAccount(accounts, accountID, method, currency); problem != "" {
		return fmt.Errorf("%s", problem)
	}
	return nil
}
