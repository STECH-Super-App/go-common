// Package apiversion is how a service answers differently per public API
// version (spec 2026-11-30 §5.4).
//
// api-gateway owns API versions: it reads the version from the path (/v2/...)
// or serves an unversioned path as the configured default, deletes any
// X-Api-Version a client sent, and writes its own on the proxied request. A
// service's routes carry no version segment (lintguards.VersionSegmentInRoutes)
// and a service never reads the header itself (lintguards.APIVersionHeaderReads):
// a route whose behaviour changes between versions is registered once, with a
// Handler that picks the variant.
//
//	g.GET("/listings/:id", apiversion.Handler(
//		apiversion.Since(1, h.GetListingV1),
//		apiversion.Since(2, h.GetListing),
//	))
//
// A route that did not change keeps its plain handler: it answers every
// version. The package hands no service the version number — a handler that
// branched on it would be the per-version if-chain this helper replaces.
package apiversion

import (
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/STECH-Super-App/go-common/pkg/errors"
)

// Header carries the request's API version from api-gateway to a service, as
// a decimal number ("1"). The gateway deletes a client's copy at the edge
// (trustedheaders.GatewayStated, part of StripAtEdge) and always writes its own.
const Header = "X-Api-Version"

// ReasonMissing answers a request that reached a Handler without a valid
// Header: it did not come through the gateway, or the gateway is older than
// the route.
const ReasonMissing = "COMMON_API_VERSION_MISSING"

// maxVersion is the highest version the gateway can name (v1 … v999).
const maxVersion = 999

// Parse reads a version as the gateway writes it: 1 … 999 in canonical decimal
// form — ASCII digits only, no sign, no leading zero, no spaces.
func Parse(s string) (int, bool) {
	if s == "" || len(s) > 3 || s[0] == '0' {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// Variant is one entry of a Handler: from version `since` on, the route is
// answered by handler, or — when removed — it no longer exists.
type Variant struct {
	since   int
	handler echo.HandlerFunc
	removed bool
}

// Since answers the route with h for version v and every later version, until
// the next Variant takes over.
func Since(v int, h echo.HandlerFunc) Variant {
	return Variant{since: v, handler: h}
}

// Removed ends the route at version v: from v on it answers 404, as an unknown
// route does, until a later Since brings it back.
func Removed(v int) Variant {
	return Variant{since: v, removed: true}
}

// Handler returns a handler that answers each request with the newest variant
// whose version is at or below the request's Header:
//
//   - no variant at or below it, or the newest one is Removed → 404
//     (echo.ErrNotFound, rendered as COMMON_NOT_FOUND, like an unknown route);
//   - Header missing or not a version → 400 ReasonMissing.
//
// The variants are a programming decision, so a wrong list panics when the
// route is registered, never per request: no variants, a version outside
// 1 … 999, versions not strictly ascending, Removed first, or Since with a nil
// handler.
func Handler(variants ...Variant) echo.HandlerFunc {
	mustBeValid(variants)
	list := append([]Variant(nil), variants...)

	return func(c echo.Context) error {
		version, ok := Parse(c.Request().Header.Get(Header))
		if !ok {
			return errors.New(http.StatusBadRequest).
				Reason(ReasonMissing).
				Message("missing or malformed X-Api-Version").
				Build()
		}
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].since > version {
				continue
			}
			if list[i].removed {
				return echo.ErrNotFound
			}
			return list[i].handler(c)
		}
		return echo.ErrNotFound
	}
}

func mustBeValid(variants []Variant) {
	if len(variants) == 0 {
		panic("apiversion.Handler: no variants")
	}
	if variants[0].removed {
		panic("apiversion.Handler: the first variant is Removed — a route cannot be removed before it exists")
	}
	for i, v := range variants {
		if v.since < 1 || v.since > maxVersion {
			panic(fmt.Sprintf("apiversion.Handler: variant %d names version %d, outside 1 … %d", i, v.since, maxVersion))
		}
		if i > 0 && v.since <= variants[i-1].since {
			panic(fmt.Sprintf("apiversion.Handler: versions must be strictly ascending, variant %d (%d) follows %d",
				i, v.since, variants[i-1].since))
		}
		if !v.removed && v.handler == nil {
			panic(fmt.Sprintf("apiversion.Handler: variant %d (version %d) has a nil handler", i, v.since))
		}
	}
}
