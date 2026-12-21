package robosats

import (
	"fmt"
	"strings"
	"testing"
)

func TestNativeOrderID(t *testing.T) {
	for _, tc := range []struct{ coordinator, listing, want string }{
		{"lake", "lake:42", "42"}, {"lake", "42", "42"}, {"lake", "temple:42", ""},
		{"lake", "lake:lake:42", ""}, {"lake", "lake:42?x", ""}, {"lake", "lake:0", ""},
		{"", "42", ""}, {"lake:42", "42", ""}, {"lake", " 42", ""}, {"lake", "42.0", ""},
	} {
		id, err := NativeOrderID(tc.coordinator, tc.listing)
		if id != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%q %q: got %q, %v", tc.coordinator, tc.listing, id, err)
		}
	}
}

func TestFederationUnifiesLookupAndRejectsAmbiguousDestinations(t *testing.T) {
	a, b := strings.Repeat("a", 56), strings.Repeat("b", 56)
	entry := func(alias, host string) string {
		return fmt.Sprintf(`{"federated":true,"shortAlias":%q,"mainnet":{"onion":"http://%s.onion/"}}`, alias, host)
	}
	body := []byte(`{"LakeBitcoin":` + entry("lake", a) + `}`)
	sources, registry, err := Federation(body)
	if err != nil || len(sources) != 1 || sources[0].Alias != "lake" {
		t.Fatalf("sources %v: %v", sources, err)
	}
	for _, id := range []string{"LakeBitcoin", "lake", a} {
		if registry[id] != "http://"+a+".onion" || registry[id] != sources[0].Onion {
			t.Errorf("%q resolves to %q", id, registry[id])
		}
	}
	for _, alias := range []string{"lake", "LakeBitcoin", a} {
		if _, _, err := Federation([]byte(`{"LakeBitcoin":` + entry("lake", a) + `,"other":` + entry(alias, b) + `}`)); err == nil {
			t.Errorf("accepted conflict for %q", alias)
		}
	}
}
