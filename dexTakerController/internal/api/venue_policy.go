package api

import (
	"net/http"
	"strings"

	"commons/apierror"
	"dexTakerController/internal/db"
)

const codeVenueDisabled = "venue_disabled"

func (s *Server) checkVenueAllowed(dexSlug, spotProvider, hedgeVenue string) error {
	if !s.venuePolicy.Enforce {
		return nil
	}
	if dex := strings.TrimSpace(dexSlug); dex != "" {
		key := string(db.DexPlatformFromSlug(dex))
		if key == "" {
			key = strings.ToLower(dex)
		}
		if !s.venuePolicy.AllowedDEX[key] {
			return apierror.Newf(codeVenueDisabled,
				"Live trade execution for DEX %q is disabled on this Taker Controller.", dex).
				WithStatus(http.StatusForbidden)
		}
	}
	if spot := strings.ToLower(strings.TrimSpace(spotProvider)); spot != "" {
		if !s.venuePolicy.AllowedSpot[spot] {
			return apierror.Newf(codeVenueDisabled,
				"Live spot execution for exchange %q is disabled on this Taker Controller.", spotProvider).
				WithStatus(http.StatusForbidden)
		}
	}
	if hedge := strings.ToLower(strings.TrimSpace(hedgeVenue)); hedge != "" {
		if !s.venuePolicy.AllowedHedge[hedge] {
			return apierror.Newf(codeVenueDisabled,
				"Live hedge execution for venue %q is disabled on this Taker Controller.", hedgeVenue).
				WithStatus(http.StatusForbidden)
		}
	}
	return nil
}
