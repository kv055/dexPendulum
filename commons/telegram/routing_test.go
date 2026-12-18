package telegram

import "testing"

func TestOwnerOfRoutesEveryEmittedCallbackFormat(t *testing.T) {
	cases := map[string]UpdateOwner{
		"yes:abc":         OwnerFiat,
		"no:abc":          OwnerFiat,
		"pick:abc:42":     OwnerFiat,
		"pay:yes:1z":      OwnerFiat,
		"pay:no:1z":       OwnerFiat,
		"reply:bisq:123":  OwnerTaker,
		"unknown:payload": OwnerTaker,
		"":                OwnerTaker,
		"payout:1":        OwnerTaker, // prefix match is exact, not "starts with pay"
	}
	for data, want := range cases {
		if got := OwnerOf(Update{CallbackQuery: &CallbackQuery{Data: data}}); got != want {
			t.Errorf("OwnerOf(%q) = %s, want %s", data, got, want)
		}
	}
	if got := OwnerOf(Update{Message: &IncomingMessage{Text: "yes:abc"}}); got != OwnerTaker {
		t.Errorf("messages must route to the taker, got %s", got)
	}
}

func TestFromConfiguredChat(t *testing.T) {
	group := &Chat{ID: -1001, Type: "supergroup"}
	cases := []struct {
		name string
		u    Update
		chat string
		want bool
	}{
		{"callback in chat", Update{CallbackQuery: &CallbackQuery{From: &User{ID: 5}, Message: &IncomingMessage{Chat: group}}}, "-1001", true},
		{"callback from private operator", Update{CallbackQuery: &CallbackQuery{From: &User{ID: 77}}}, "77", true},
		{"callback from stranger", Update{CallbackQuery: &CallbackQuery{From: &User{ID: 5}, Message: &IncomingMessage{Chat: &Chat{ID: 5}}}}, "77", false},
		{"message in chat", Update{Message: &IncomingMessage{Chat: group}}, "-1001", true},
		{"message elsewhere", Update{Message: &IncomingMessage{Chat: &Chat{ID: 9}}}, "-1001", false},
		{"no chat configured", Update{Message: &IncomingMessage{Chat: &Chat{ID: 9}}}, "", false},
		{"empty update", Update{}, "9", false},
	}
	for _, tc := range cases {
		if got := FromConfiguredChat(tc.u, tc.chat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
