package robosats

import (
	"commons/apierror"
	identity "commons/robosats"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const DefaultFederationURL = identity.DefaultFederationURL

func LoadFederation(ctx context.Context, client *http.Client, registry map[string]string, source string) (map[string]string, error) {
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("invalid RoboSats federation URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("RoboSats federation registry: %w", apierror.FromResponse(res, "the RoboSats federation registry"))
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return MergeFederation(registry, body)
}

// RegistryFromOnions keys coordinators by onion hostname so a configured
// ROBOSATS_URL still resolves, and federation aliases can be merged on top.
func RegistryFromOnions(onions []string) map[string]string {
	out := make(map[string]string, len(onions))
	for _, onion := range onions {
		endpoint, id, ok := identity.Onion(onion)
		if !ok {
			continue
		}
		out[id] = endpoint
	}
	return out
}

// MergeFederation preserves configured destinations on an invalid or conflicting refresh.
func MergeFederation(registry map[string]string, body []byte) (map[string]string, error) {
	_, discovered, err := identity.Federation(body)
	if err != nil {
		return nil, err
	}
	for id, endpoint := range registry {
		if other, ok := discovered[id]; ok && other != endpoint {
			return nil, fmt.Errorf("conflicting RoboSats coordinator %q", id)
		}
		discovered[id] = endpoint
	}
	return discovered, nil
}

func TradeRef(coordinatorID, orderID string) string {
	coordinatorID = strings.TrimSpace(coordinatorID)
	orderID = strings.TrimSpace(orderID)
	if coordinatorID == "" {
		return orderID
	}
	return coordinatorID + ":" + orderID
}

func SplitTradeRef(ref string) (coordinatorID, orderID string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	coordinatorID, orderID, ok := strings.Cut(ref, ":")
	if !ok {
		return "", ref
	}
	return strings.TrimSpace(coordinatorID), strings.TrimSpace(orderID)
}

// AddConfiguredCoordinators disables conflicting aliases instead of silently
// routing orders to whichever configuration happened to be applied last.
func AddConfiguredCoordinators(registry map[string]string, spec, baseURL string) []string {
	var conflicts []string
	bind := func(id, endpoint string) {
		id = strings.TrimSpace(id)
		endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
		canonical, host, ok := identity.Onion(endpoint)
		if ok {
			endpoint = canonical
		}
		previous, exists := registry[id]
		if !identity.ValidAlias(id, host) || endpoint == "" || (exists && previous != endpoint) {
			registry[id] = ""
			conflicts = append(conflicts, id)
			return
		}
		registry[id] = endpoint
	}
	for _, part := range strings.Split(spec, ",") {
		if id, endpoint, ok := strings.Cut(part, "="); ok {
			bind(id, endpoint)
		}
	}
	if strings.TrimSpace(baseURL) != "" {
		bind("configured", baseURL)
	}
	return conflicts
}
