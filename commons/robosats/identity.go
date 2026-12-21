// Package robosats defines the identities shared by discovery and execution.
package robosats

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const DefaultFederationURL = "https://raw.githubusercontent.com/RoboSats/robosats/main/frontend/static/federation.json"

// DefaultCoordinatorURLs supplies the same fallback endpoints to polling and execution.
func DefaultCoordinatorURLs() []string {
	return []string{
		"http://ngdk7ocdzmz5kzsysa3om6du7ycj2evxp2f2olfkyq37htx3gllwp2yd.onion",
		"http://mmhaqzuirth5rx7gl24d4773lknltjhik57k7ahec5iefktezv4b3uid.onion",
		"http://4t4jxmivv6uqej6xzx2jx3fxh75gtt65v3szjoqmc4ugdlhipzdat6yd.onion",
		"http://otmoonrndnrddqdlhu6b36heunmbyw3cgvadqo2oqeau3656wfv7fwad.onion",
	}
}

var (
	aliasPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)
	orderPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	onionPattern = regexp.MustCompile(`^[a-z2-7]{56}$`)
)

func ValidCoordinator(id string) bool { return aliasPattern.MatchString(id) }

// ValidAlias reserves onion host IDs for their own endpoints, even if the
// other coordinator is missing from this version of the registry.
func ValidAlias(id, host string) bool {
	return ValidCoordinator(id) && (!onionPattern.MatchString(id) || id == host)
}

// NativeOrderID accepts a listing reference or a native ID already bound to
// a coordinator. Never infer the destination from the supplied order ID.
func NativeOrderID(coordinator, offer string) (string, error) {
	if !ValidCoordinator(coordinator) {
		return "", fmt.Errorf("invalid RoboSats coordinator")
	}
	id := strings.TrimPrefix(offer, coordinator+":")
	if !orderPattern.MatchString(id) {
		return "", fmt.Errorf("invalid RoboSats order for coordinator %q", coordinator)
	}
	return id, nil
}

type Coordinator struct {
	Alias string `json:"alias"`
	Onion string `json:"onion"`
}

// Onion returns the canonical endpoint and its alias-independent fallback ID.
func Onion(raw string) (endpoint, id string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.User != nil || u.Host != u.Hostname() || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	id, ok = strings.CutSuffix(host, ".onion")
	if !ok || !onionPattern.MatchString(id) {
		return "", "", false
	}
	return "http://" + host, id, true
}

// Federation returns one polling source per onion, plus execution lookups
// for the short alias, original registry key and hostname. Never let map
// iteration order decide which coordinator receives a trade.
func Federation(body []byte) ([]Coordinator, map[string]string, error) {
	var entries map[string]struct {
		Federated  bool   `json:"federated"`
		ShortAlias string `json:"shortAlias"`
		Mainnet    struct {
			Onion string `json:"onion"`
		} `json:"mainnet"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, nil, fmt.Errorf("decode RoboSats federation: %w", err)
	}
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	byOnion := make(map[string]Coordinator)
	registry := make(map[string]string)
	for _, key := range keys {
		entry := entries[key]
		endpoint, host, ok := Onion(entry.Mainnet.Onion)
		if !entry.Federated || !ok {
			continue
		}
		name := strings.TrimSpace(key)
		alias := strings.TrimSpace(entry.ShortAlias)
		if alias == "" {
			alias = name
		}
		if !ValidCoordinator(alias) {
			continue
		}
		for _, id := range []string{alias, name, host} {
			if !ValidCoordinator(id) {
				continue
			}
			if !ValidAlias(id, host) || (registry[id] != "" && registry[id] != endpoint) {
				return nil, nil, fmt.Errorf("ambiguous RoboSats coordinator %q", id)
			}
			registry[id] = endpoint
		}
		if _, exists := byOnion[endpoint]; !exists {
			byOnion[endpoint] = Coordinator{Alias: alias, Onion: endpoint}
		}
	}
	if len(byOnion) == 0 {
		return nil, nil, fmt.Errorf("federation registry contains no valid federated mainnet onions")
	}
	sources := make([]Coordinator, 0, len(byOnion))
	for _, c := range byOnion {
		sources = append(sources, c)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Onion < sources[j].Onion })
	return sources, registry, nil
}
