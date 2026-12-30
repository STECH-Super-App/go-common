// Package violations holds one violation of every guard: the forbidigo and
// depguard rules of .golangci.strict.yml (scripts/check-guards.sh lints it and
// fails when a rule stops firing) and the AST rules of pkg/lintguards (its test
// scans it). It lives under testdata so `go build ./...` and `go test ./...`
// skip it.
package violations

import (
	"context"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/segmentio/kafka-go"
	"google.golang.org/grpc"

	usersv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/users/v1"
	"github.com/STECH-Super-App/go-common/pkg/apiversion"
	"github.com/STECH-Super-App/go-common/pkg/auth"
	"github.com/STECH-Super-App/go-common/pkg/clientip"
	"github.com/STECH-Super-App/go-common/pkg/events"
	"github.com/STECH-Super-App/go-common/pkg/outbox"
)

func kafkaWriterLiteral() *kafka.Writer {
	return &kafka.Writer{Addr: kafka.TCP("x:9092")} // lintguards: kafka.Writer literal
}

func kafkaNewWriter() *kafka.Writer {
	return kafka.NewWriter(kafka.WriterConfig{}) // want forbidigo: kafka.NewWriter
}

func bareEcho() *echo.Echo {
	return echo.New() // want forbidigo: echo.New
}

func notify() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt) // want forbidigo: signal.Notify
}

func stdlibLog() {
	log.Printf("hello") // want depguard: log
}

func headerLiteral(r *http.Request) string {
	return r.Header.Get("X-Forwarded-For") // lintguards: client address header
}

func clientIP(c echo.Context) string {
	return c.RealIP() // want forbidigo: RealIP
}

func xffConstant() string {
	return echo.HeaderXForwardedFor // want forbidigo: HeaderXForwardedFor
}

func peerAddress(r *http.Request) string {
	return r.RemoteAddr // want forbidigo: RemoteAddr
}

func authHeaderConstant() string {
	return auth.HeaderRealIP // want forbidigo: auth.HeaderRealIP
}

func assertClientAddress(h http.Header) {
	clientip.Set(h, netip.Addr{}) // want forbidigo: clientip.Set
}

func httpClientLiteral() *http.Client {
	return &http.Client{} // lintguards: http.Client literal
}

func httpDefaultClient() *http.Client {
	return http.DefaultClient // want forbidigo: http.DefaultClient
}

func dial() (*grpc.ClientConn, error) {
	return grpc.NewClient("x:1") // want forbidigo: grpc.NewClient
}

func bareGRPCServer() *grpc.Server {
	return grpc.NewServer() // lintguards: hand-built gRPC server
}

func cjson(c echo.Context) error {
	return c.JSON(200, nil)
}

// --- release 2 guards (outbox, consumer, idempotency) ---

func idempotencyHeader(r *http.Request) string {
	return r.Header.Get("Idempotency-Key") // lintguards: Idempotency-Key header literal
}

func idempotencyTable() string {
	return "INSERT INTO idempotency_records (key) VALUES ($1)" // lintguards: hand-rolled idempotency table
}

func libraryIdempotencyTable() string {
	return "SELECT resource_id FROM common_idempotency_keys WHERE key = $1" // lintguards: hand-rolled idempotency table (the library's own table is not a service's to read)
}

func idempotencyHeaderValues(r *http.Request) []string {
	return r.Header.Values("idempotency-key") // lintguards: Idempotency-Key header literal (any case, any accessor)
}

func dedupTable() string {
	return "INSERT INTO processed_events (event_id) VALUES ($1)" // lintguards: hand-rolled deduplicator
}

func outboxSQL() string {
	return "SELECT id FROM outbox_messages WHERE status = 'pending'" // lintguards: hand-rolled outbox access
}

var handBuiltRow = outbox.Message{} // lintguards: hand-built outbox row

func memoryDedup() events.Deduplicator {
	return events.NewMemoryDeduplicator() // want forbidigo: NewMemoryDeduplicator; lintguards: in-memory deduplicator
}

func oldDedup(pool *pgxpool.Pool) *outbox.Deduplicator {
	return outbox.NewDeduplicator(pool) // want forbidigo: outbox.NewDeduplicator; lintguards (opt-in): pool in a handler package
}

func readerLoop(ctx context.Context, r *kafka.Reader) {
	for {
		m, err := r.FetchMessage(ctx) // want forbidigo: kafka.Reader.FetchMessage
		if err != nil {
			return
		}
		_ = r.CommitMessages(ctx, m) // want forbidigo: kafka.Reader.CommitMessages
	}
}

func legacyHandler(d *events.Dispatcher) {
	events.Handle(d, func(context.Context, *usersv1.UserRegistered) error { return nil }) // lintguards (opt-in): legacy event handler form
}

// --- API versions (spec 2026-11-30 §5.5) ---

// versionedPrefix is a same-file string constant: the route rule reads its value.
const versionedPrefix = "/v2"

func versionedRoutes(e *echo.Echo, h echo.HandlerFunc) {
	e.GET("/v1/fetch", h)        // lintguards: version segment in a route
	_ = e.Group("/v2")           // lintguards: version segment in a route
	_ = e.Group(versionedPrefix) // lintguards: version segment in a route
}

func apiVersionHeader(r *http.Request) string {
	_ = apiversion.Header                // lintguards: API version header read
	return r.Header.Get("X-Api-Version") // lintguards: API version header read
}

// --- Kafka topic names: a topic is named only through pkg/events, the calls
// dev-setup's drift check reads ---

func topicReader() kafka.ReaderConfig {
	return kafka.ReaderConfig{Topic: "user.events"} // lintguards: Kafka topic name literal
}

func topicNamePieces(base, group string) []string {
	return []string{
		"media.events.dlq.chat",  // lintguards: Kafka topic name literal
		base + ".retry." + group, // lintguards: Kafka topic name literal
		"%s.dlq.%s",              // lintguards: Kafka topic name literal
	}
}

// --- internal HTTP calls: services call each other over gRPC ---

func internalHTTPCalls(e *echo.Echo, base, id string) []string {
	_ = e.Group("/internal") // lintguards: internal HTTP call
	return []string{
		base + "/internal/ratings?" + id,           // lintguards: internal HTTP call
		"%s/internal/rent/listings/%s",             // lintguards: internal HTTP call
		"%s:%d/internal/users",                     // lintguards: internal HTTP call
		"http://sale-service-nginx/internal/geo",   // lintguards: internal HTTP call
		os.Getenv("SALE_INTERNAL_URL"),             // lintguards: internal HTTP call
		"order-service/internal/domain/order",      // an import path
		"/x/internal/y",                            // not the first segment
		"https://api.example.com/v/internal/y",     // not the first segment
		"/internalize",                             // another word
		"/internal/centrifugo/proxy",               // Centrifugo asks here: no call between services
		"SALE_INTERNAL_URL is not set",             // prose
		"the /internal/ratings seam is not served", // prose
	}
}

// --- lookalikes: NOT reported (R12). Everything below is legitimate; the
// lintguards test fails when any rule flags a line from here down. ---

func lookalikes() []string {
	return []string{
		"SELECT id FROM orders WHERE idempotency_key = $1",                      // a column, not a table
		"INSERT INTO conversation_processed_events(event_id) VALUES($1)",        // a longer table name
		"SELECT 1 FROM conversation_messages WHERE client_idempotency_key = $1", // a column
		"Content-Type,Authorization,Idempotency-Key,Range",                      // a CORS / config default
		"Idempotency-Key",               // an allow-list entry or field name, not a read
		"order.events consumer enabled", // prose: a log line that mentions a topic
		"media.upload_cleanup.retry",    // a dotted log event; a tier word has a dot after it
		"app.events_total",              // a metric name
	}
}

// note stands for any call that is not a route registration.
func note(string) {}

func routeLookalikes(e *echo.Echo, h echo.HandlerFunc) {
	e.GET("/vehicles", h)                 // no version segment
	e.GET("/v1x", h)                      // v1x is not a version
	e.GET("/:v1", h)                      // a path parameter, not the segment v1
	note("/v1/fetch")                     // not a route registration
	_ = apiversion.Handler                // the helper is the way
	_ = "X-Api-Version"                   // naming the header is not a read
	_ = e.Group("/settings/app-versions") // a word containing "v", not a version
}

// plainPrefix is a same-file constant with no version segment.
const plainPrefix = "/settings"

func constLookalikes(e *echo.Echo) {
	_ = e.Group(plainPrefix) // a constant without a version segment
}
