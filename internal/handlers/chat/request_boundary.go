package chat

import (
	"net/http"

	"9router/proxy/internal/handlerutil"
)

// validateRequestBoundary runs the shared capability scan before any cache
// lookup, tier selection or dispatch.
//
// The detector may stop at a depth/node limit with media possibly still
// unseen. That is an explicit incomplete result, not "no media": refusing it
// as a typed 400 keeps a late image from being silently routed to a seat that
// cannot serve it. A complete scan admits the request unchanged.
//
// validateCapabilityScan is owned by the media/capability code: this boundary
// only decides the HTTP answer, so the body parsing stays in one place.
func validateRequestBoundary(w http.ResponseWriter, body []byte) bool {
	if err := validateCapabilityScan(body); err != nil {
		handlerutil.WriteJSONErrorType(w, http.StatusBadRequest, "invalid_request", "invalid_request", err.Error())
		return false
	}
	return true
}
