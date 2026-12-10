package middleware

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// This file uses only names that predate go-common#173 (LocaleMiddleware,
// LocaleClientInterceptor, LocaleHeader, LocaleMetadataKey), so it compiles
// against the old locale.go too: the revert proof runs it there with
// `go test -overlay` and watches it fail with grpc-go's codes.Internal.

// localeEcho is the request path of go-common#173 end to end, in process: an
// Echo route behind LocaleMiddleware whose handler makes one real unary gRPC
// call (grpc.health.v1 Check, over bufconn) through LocaleClientInterceptor.
// The server records the x-user-locale metadata each call carried.
type localeEcho struct {
	e        *echo.Echo
	received chan []string
}

func newLocaleEcho(t *testing.T) *localeEcho {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	received := make(chan []string, 1)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(func(
		ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
	) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		received <- md.Get(LocaleMetadataKey)
		return handler(ctx, req)
	}))
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(LocaleClientInterceptor()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)

	e := echo.New()
	e.Use(LocaleMiddleware())
	e.GET("/probe", func(c echo.Context) error {
		if _, err := client.Check(c.Request().Context(), &healthpb.HealthCheckRequest{}); err != nil {
			return c.String(http.StatusServiceUnavailable, err.Error())
		}
		return c.NoContent(http.StatusOK)
	})
	return &localeEcho{e: e, received: received}
}

func (l *localeEcho) serve(locale string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	req.Header.Set(LocaleHeader, locale)
	rec := httptest.NewRecorder()
	l.e.ServeHTTP(rec, req)
	return rec
}

// go-common#173: a header grpc-go cannot carry must not fail the outbound
// call. Before the fix each of these answered 503 with `rpc error: code =
// Internal desc = header key "x-user-locale" contains value with non-printable
// ASCII characters`, and the server never saw a call.
func TestLocale_MalformedHeaderStillCompletesOutboundGRPCCall(t *testing.T) {
	for _, raw := range []string{"ру", "ru\tRU"} {
		t.Run(raw, func(t *testing.T) {
			l := newLocaleEcho(t)

			rec := l.serve(raw)

			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %q; want 200 (the gRPC call must complete without the locale)", rec.Code, rec.Body.String())
			}
			select {
			case got := <-l.received:
				if len(got) != 0 {
					t.Fatalf("server received %s %q, want none", LocaleMetadataKey, got)
				}
			default:
				t.Fatal("the gRPC server saw no call")
			}
		})
	}
}

// The happy path over the same wire: a well-formed locale still arrives.
func TestLocale_WellFormedHeaderReachesGRPCServer(t *testing.T) {
	l := newLocaleEcho(t)

	rec := l.serve("ru-RU")

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %q; want 200", rec.Code, rec.Body.String())
	}
	select {
	case got := <-l.received:
		if len(got) != 1 || got[0] != "ru-RU" {
			t.Fatalf("server received %s %q, want [ru-RU]", LocaleMetadataKey, got)
		}
	default:
		t.Fatal("the gRPC server saw no call")
	}
}
