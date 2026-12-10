// Locale propagation helpers.
//
// X-User-Locale is the request-time UI-language signal. The client sends it on
// every HTTP request; the gateway forwards it as-is. Downstream services read
// it via LocaleFromContext (HTTP) or LocaleFromGRPCContext (gRPC).
//
// # The value is checked, never trusted
//
// The header is typed by the client and nothing upstream checks it: api-gateway
// passes it through, and net/http accepts bytes >= 0x80 and an inner TAB in a
// header value. LocaleClientInterceptor copies it into outgoing gRPC metadata,
// and grpc-go refuses to send a non-"-bin" metadata value holding any byte
// outside 0x20–0x7E: the call fails with codes.Internal before anything goes on
// the wire. Forwarded unchecked, `X-User-Locale: ру` failed every outbound gRPC
// call of that request — and, behind a process-wide circuit breaker, everyone
// else's calls too (go-common#173).
//
// So every place a locale enters this process or leaves it goes through one
// rule, CleanLocale:
//
//   - LocaleMiddleware (HTTP ingress) parks only a clean value on the context;
//   - LocaleFromContext (the handler's direct header read) returns only a clean
//     value, so a handler never renders with a value the interceptor would drop;
//   - LocaleFromGRPCContext (gRPC ingress) returns only a clean value;
//   - LocaleClientInterceptor (gRPC egress) forwards only a clean value, as
//     defence in depth for a context that got its locale through WithLocale.
//
// A value that fails the rule means "no preference" (""), exactly like an
// absent header: the resolution chains downstream (user preference, then the
// platform default) apply. It never fails the request. The locale is an
// optional hint; refusing a request because its hint held an odd character
// would turn a display nicety into an availability risk — the same stance
// pkg/requestid takes for X-Request-ID. Nothing is logged or counted either,
// as pkg/requestid logs nothing for a malformed id: a junk hint has no operator
// consequence once it is dropped.

package middleware

import (
	"context"

	"github.com/labstack/echo/v4"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	// LocaleHeader is the HTTP header carrying the requester's UI language.
	LocaleHeader = "X-User-Locale"

	// LocaleMetadataKey is the gRPC metadata key. gRPC normalizes header names
	// to lowercase, so this is the wire form.
	LocaleMetadataKey = "x-user-locale"

	// MaxLocaleLength bounds an accepted locale, in bytes (every accepted byte
	// is ASCII, so bytes and characters agree). 35 is the floor RFC 5646
	// §4.4.1 sets for a protocol that limits tag length ("MUST allow for
	// language tags of at least 35 characters": language 8 + script 5 +
	// region 4 + two variants 9 each), so no well-formed tag a client chooses
	// is refused, while a header-sized blob that would only cost metadata
	// bytes on every downstream call is.
	MaxLocaleLength = 35
)

// CleanLocale returns the locale to use for raw and whether raw holds one.
//
// It trims ASCII spaces and TABs at both ends (the optional whitespace HTTP
// allows around a header value), then accepts the rest when it is 1 to
// MaxLocaleLength bytes, starts with an ASCII letter, and holds only ASCII
// letters, digits, '-' and '_'. Anything else — empty, over-long, a leading
// '-' or digit, an inner space, TAB, CR, LF or any non-ASCII byte — returns
// ("", false), which every caller treats as "no preference".
//
// The shape is a language tag, loosely: BCP 47 (`ru`, `en`, `ru-RU`,
// `zh-Hant-TW`) and the POSIX-style underscore form (`ru_RU`) both pass,
// because the consumers are lenient about form — pkg/i18n matches with
// language.Parse and falls back to en on anything it cannot parse, and
// chat-service only asks whether the value starts with "ru". The rule does not
// decide which locales are supported; it decides which bytes are safe to carry
// (every accepted byte is printable ASCII, so grpc-go always sends it) and
// keeps the value small. The web and mobile apps send `ru`, `kk` or `en`
// (frontend `packages/i18n` SUPPORTED_LOCALES).
//
// The value is returned as sent apart from the trim: no case folding, no '_'
// to '-' rewrite, so a consumer sees what the client chose.
func CleanLocale(raw string) (string, bool) {
	v := trimOWS(raw)
	if v == "" || len(v) > MaxLocaleLength || !isASCIILetter(v[0]) {
		return "", false
	}
	for i := 1; i < len(v); i++ {
		switch c := v[i]; {
		case isASCIILetter(c), c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return "", false
		}
	}
	return v, true
}

// trimOWS strips the HTTP optional whitespace (space and horizontal TAB) from
// both ends. strings.TrimSpace would also strip CR, LF and Unicode spaces; a
// value carrying those is malformed, not padded, and the loop refuses it.
func trimOWS(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// cleanOrEmpty is CleanLocale for callers that only need the value: "" for
// anything CleanLocale refuses.
func cleanOrEmpty(raw string) string {
	v, _ := CleanLocale(raw)
	return v
}

// LocaleFromContext returns the X-User-Locale value on the incoming Echo
// request as CleanLocale cleaned it, or "" if it is absent or malformed. Empty
// string is a valid sentinel meaning "no preference"; downstream resolution
// chains apply the default.
//
// It reads the header directly, so it works on a route without
// LocaleMiddleware, and it applies the same rule the middleware and
// LocaleClientInterceptor apply: what a handler renders with is what a
// downstream gRPC call carries.
func LocaleFromContext(c echo.Context) string {
	return cleanOrEmpty(c.Request().Header.Get(LocaleHeader))
}

// localeKey is unexported and typed to prevent collisions with other ctx values.
type localeKey struct{}

// WithLocale returns a derived context carrying the locale value. Used by
// LocaleMiddleware (writer) and LocaleClientInterceptor (reader).
//
// It stores the value as given — it is the low-level primitive, like
// requestid.IntoContext. LocaleMiddleware cleans before it stores, and
// LocaleClientInterceptor cleans again before it forwards, so a malformed
// value stored here is dropped at egress rather than failing the call.
func WithLocale(ctx context.Context, locale string) context.Context {
	return context.WithValue(ctx, localeKey{}, locale)
}

// localeFromCtx is the read counterpart to WithLocale. Unexported because
// LocaleClientInterceptor and the Echo middleware are the only legitimate
// readers; handlers should use LocaleFromContext (which reads the header
// directly and is pinned to the Echo context).
func localeFromCtx(ctx context.Context) string {
	v, _ := ctx.Value(localeKey{}).(string)
	return v
}

// LocaleMiddleware reads X-User-Locale off the incoming Echo request and
// stores it in the request's context.Context, so any gRPC call made
// downstream from the handler picks it up via LocaleClientInterceptor.
//
// A malformed value (see CleanLocale) is stored as "" — no preference — and
// the request proceeds: the header is an optional hint, so it never earns a
// 400. The request header itself is left as it arrived.
func LocaleMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			locale := cleanOrEmpty(c.Request().Header.Get(LocaleHeader))
			ctx := WithLocale(c.Request().Context(), locale)
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

// LocaleFromGRPCContext returns the locale from the x-user-locale metadata
// key on the incoming gRPC call as CleanLocale cleaned it, or "" if absent or
// malformed. If multiple values were sent (gRPC permits this), the first wins
// — a malformed first value yields "", it does not fall through to the next.
func LocaleFromGRPCContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	v := md.Get(LocaleMetadataKey)
	if len(v) == 0 {
		return ""
	}
	return cleanOrEmpty(v[0])
}

// LocaleClientInterceptor returns a UnaryClientInterceptor that copies the
// locale from the calling Go context (typically set by LocaleMiddleware on
// the inbound HTTP handler) into outgoing gRPC metadata under
// LocaleMetadataKey. If the context has no locale, or one CleanLocale
// refuses, no metadata is added and the call goes ahead: grpc-go would fail
// the whole call with codes.Internal on a value holding a byte outside
// 0x20–0x7E, and a dropped hint costs the callee nothing.
func LocaleClientInterceptor() grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		if locale := cleanOrEmpty(localeFromCtx(ctx)); locale != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, LocaleMetadataKey, locale)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}
