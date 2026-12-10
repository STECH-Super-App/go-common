package middleware

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestLocaleFromContext_HeaderPresent(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(LocaleHeader, "kk")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	got := LocaleFromContext(c)

	if got != "kk" {
		t.Fatalf("LocaleFromContext = %q, want %q", got, "kk")
	}
}

func TestLocaleFromContext_HeaderAbsent(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	got := LocaleFromContext(c)

	if got != "" {
		t.Fatalf("LocaleFromContext = %q, want empty string", got)
	}
}

func TestLocaleMiddleware_StoresInContext(t *testing.T) {
	e := echo.New()
	e.Use(LocaleMiddleware())

	var captured string
	e.GET("/probe", func(c echo.Context) error {
		captured = localeFromCtx(c.Request().Context())
		return c.NoContent(204)
	})

	req := httptest.NewRequest("GET", "/probe", nil)
	req.Header.Set(LocaleHeader, "kk")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if captured != "kk" {
		t.Fatalf("ctx locale = %q, want %q", captured, "kk")
	}
}

func TestLocaleMiddleware_AbsentHeader(t *testing.T) {
	e := echo.New()
	e.Use(LocaleMiddleware())

	var captured string
	e.GET("/probe", func(c echo.Context) error {
		captured = localeFromCtx(c.Request().Context())
		return c.NoContent(204)
	})

	req := httptest.NewRequest("GET", "/probe", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if captured != "" {
		t.Fatalf("ctx locale = %q, want empty", captured)
	}
}

func TestLocaleFromGRPCContext_Present(t *testing.T) {
	md := metadata.New(map[string]string{LocaleMetadataKey: "ru"})
	ctx := metadata.NewIncomingContext(context.Background(), md)

	if got := LocaleFromGRPCContext(ctx); got != "ru" {
		t.Fatalf("got %q, want %q", got, "ru")
	}
}

func TestLocaleFromGRPCContext_Absent(t *testing.T) {
	if got := LocaleFromGRPCContext(context.Background()); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestLocaleFromGRPCContext_MultiValueFirstWins(t *testing.T) {
	md := metadata.MD{LocaleMetadataKey: []string{"kk", "ru"}}
	ctx := metadata.NewIncomingContext(context.Background(), md)

	if got := LocaleFromGRPCContext(ctx); got != "kk" {
		t.Fatalf("got %q, want %q (first value)", got, "kk")
	}
}

func TestLocaleClientInterceptor_InjectsWhenCtxHasLocale(t *testing.T) {
	interceptor := LocaleClientInterceptor()

	var observedMD metadata.MD
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		md, ok := metadata.FromOutgoingContext(ctx)
		if !ok {
			t.Fatal("no outgoing metadata on ctx")
		}
		observedMD = md
		return nil
	}

	ctx := WithLocale(context.Background(), "kk")
	if err := interceptor(ctx, "/svc/Method", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}

	v := observedMD.Get(LocaleMetadataKey)
	if len(v) != 1 || v[0] != "kk" {
		t.Fatalf("metadata %v, want [kk]", v)
	}
}

func TestLocaleClientInterceptor_NoOpWhenCtxEmpty(t *testing.T) {
	interceptor := LocaleClientInterceptor()

	var observedMD metadata.MD
	var hadOutgoing bool
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		observedMD, hadOutgoing = metadata.FromOutgoingContext(ctx)
		return nil
	}

	if err := interceptor(context.Background(), "/svc/Method", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}

	if hadOutgoing && len(observedMD.Get(LocaleMetadataKey)) != 0 {
		t.Fatalf("interceptor injected metadata when ctx had no locale: %v", observedMD)
	}
}

// The rule behind every locale read and write (go-common#173). Accepted forms
// include everything the web and mobile apps send (ru, kk, en) and the tag
// shapes a lenient consumer can still use; refused forms are every byte grpc-go
// would refuse in metadata plus the shapes no language tag takes.
func TestCleanLocale(t *testing.T) {
	maxTag := "a" + strings.Repeat("b", MaxLocaleLength-1)

	accepted := []struct {
		name, raw, want string
	}{
		{"ru (frontend)", "ru", "ru"},
		{"kk (frontend)", "kk", "kk"},
		{"en (frontend)", "en", "en"},
		{"region subtag", "ru-RU", "ru-RU"},
		{"posix underscore", "ru_RU", "ru_RU"},
		{"script and region", "zh-Hant-TW", "zh-Hant-TW"},
		{"upper case kept as sent", "RU", "RU"},
		{"numeric region", "es-419", "es-419"},
		{"single letter", "x", "x"},
		{"exactly MaxLocaleLength", maxTag, maxTag},
		{"surrounding spaces trimmed", "  ru  ", "ru"},
		{"surrounding tabs trimmed", "\tru-RU\t", "ru-RU"},
	}
	for _, tc := range accepted {
		t.Run("accepts/"+tc.name, func(t *testing.T) {
			got, ok := CleanLocale(tc.raw)
			if !ok || got != tc.want {
				t.Fatalf("CleanLocale(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
			}
		})
	}

	refused := []struct {
		name, raw string
	}{
		{"empty", ""},
		{"spaces only", "   "},
		{"tabs only", "\t\t"},
		{"cyrillic", "ру"},
		{"latin-1 byte", "r\xe9"},
		{"invalid utf-8", "\xff\xfe"},
		{"inner tab", "ru\tRU"},
		{"inner space", "ru RU"},
		{"carriage return", "ru\r"},
		{"line feed", "ru\nX-Admin: 1"},
		{"nul", "ru\x00"},
		{"del", "ru\x7f"},
		{"leading hyphen", "-ru"},
		{"leading underscore", "_ru"},
		{"leading digit", "1ru"},
		{"accept-language list", "ru,en;q=0.9"},
		{"wildcard", "*"},
		{"dot", "ru.RU"},
		{"one over MaxLocaleLength", maxTag + "c"},
		{"header-sized", strings.Repeat("a", 8<<10)},
	}
	for _, tc := range refused {
		t.Run("refuses/"+tc.name, func(t *testing.T) {
			if got, ok := CleanLocale(tc.raw); ok || got != "" {
				t.Fatalf("CleanLocale(%q) = (%q, %v), want (\"\", false)", tc.raw, got, ok)
			}
		})
	}
}

// Every value CleanLocale accepts is one grpc-go will put in metadata: bytes
// 0x20–0x7E only (grpc-go internal/metadata ValidatePair). Checked over every
// single byte in first and inner position, so a future widening of the
// accepted set cannot let a byte grpc-go refuses through.
func TestCleanLocale_AcceptedBytesArePrintableASCII(t *testing.T) {
	for b := 0; b < 256; b++ {
		for _, raw := range []string{string([]byte{byte(b)}), "r" + string([]byte{byte(b)}) + "u"} {
			v, ok := CleanLocale(raw)
			if !ok {
				continue
			}
			for i := 0; i < len(v); i++ {
				if v[i] < 0x20 || v[i] > 0x7e {
					t.Fatalf("CleanLocale(%q) accepted byte 0x%02x", raw, v[i])
				}
			}
		}
	}
}

func TestLocaleFromContext_MalformedHeaderIsNoPreference(t *testing.T) {
	for _, raw := range []string{"ру", "ru\tRU", "-ru", strings.Repeat("a", MaxLocaleLength+1)} {
		e := echo.New()
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set(LocaleHeader, raw)
		c := e.NewContext(req, httptest.NewRecorder())

		if got := LocaleFromContext(c); got != "" {
			t.Fatalf("LocaleFromContext with header %q = %q, want empty", raw, got)
		}
	}
}

func TestLocaleFromContext_TrimsPadding(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(LocaleHeader, " ru-RU\t")
	c := e.NewContext(req, httptest.NewRecorder())

	if got := LocaleFromContext(c); got != "ru-RU" {
		t.Fatalf("LocaleFromContext = %q, want %q", got, "ru-RU")
	}
}

// A malformed header is "no preference": nothing reaches the context and the
// request is served, never refused.
func TestLocaleMiddleware_MalformedHeaderStoresNothingAndProceeds(t *testing.T) {
	for _, raw := range []string{"ру", "ru\tRU", "ru RU", "-ru"} {
		e := echo.New()
		e.Use(LocaleMiddleware())

		served := false
		captured := "unset"
		e.GET("/probe", func(c echo.Context) error {
			served = true
			captured = localeFromCtx(c.Request().Context())
			return c.NoContent(204)
		})

		req := httptest.NewRequest("GET", "/probe", nil)
		req.Header.Set(LocaleHeader, raw)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		if !served || rec.Code != 204 {
			t.Fatalf("header %q: served=%v status=%d, want the handler to run and answer 204", raw, served, rec.Code)
		}
		if captured != "" {
			t.Fatalf("header %q: ctx locale = %q, want empty", raw, captured)
		}
	}
}

func TestLocaleFromGRPCContext_MalformedIsEmpty(t *testing.T) {
	for _, raw := range []string{"ru RU", "-ru", strings.Repeat("a", MaxLocaleLength+1)} {
		md := metadata.MD{LocaleMetadataKey: []string{raw, "ru"}}
		ctx := metadata.NewIncomingContext(context.Background(), md)

		if got := LocaleFromGRPCContext(ctx); got != "" {
			t.Fatalf("LocaleFromGRPCContext with first value %q = %q, want empty (first wins, no fall-through)", raw, got)
		}
	}
}

// Defence in depth: a context that got a malformed locale through WithLocale
// (not through LocaleMiddleware) still makes the call, with no locale metadata.
func TestLocaleClientInterceptor_DropsMalformedCtxLocale(t *testing.T) {
	interceptor := LocaleClientInterceptor()

	invoked := false
	var got []string
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		invoked = true
		md, _ := metadata.FromOutgoingContext(ctx)
		got = md.Get(LocaleMetadataKey)
		return nil
	}

	ctx := WithLocale(context.Background(), "ру")
	if err := interceptor(ctx, "/svc/Method", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
	if !invoked {
		t.Fatal("invoker was not called")
	}
	if len(got) != 0 {
		t.Fatalf("metadata %v, want no %s", got, LocaleMetadataKey)
	}
}

func TestLocaleClientInterceptor_ForwardsTrimmedValue(t *testing.T) {
	interceptor := LocaleClientInterceptor()

	var got []string
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		got = md.Get(LocaleMetadataKey)
		return nil
	}

	ctx := WithLocale(context.Background(), " ru ")
	if err := interceptor(ctx, "/svc/Method", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
	if len(got) != 1 || got[0] != "ru" {
		t.Fatalf("metadata %v, want [ru]", got)
	}
}
