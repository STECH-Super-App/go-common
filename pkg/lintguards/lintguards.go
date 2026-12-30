// Package lintguards is the CI-test half of the mechanical guards that keep a
// service from re-implementing something go-common already provides (audit-fix
// campaign spec §3.4). The other half is .golangci.strict.yml.
//
// A linter cannot tell `&kafka.Writer{...}` (a hand-built writer: banned) from
// `var w *kafka.Writer` (a variable that holds one go-common built: fine), nor
// match a string literal such as "X-Forwarded-For". This package can: it parses
// the service's own source and reports
//
//   - composite literals of banned types (kafka.Writer, http.Client),
//   - string literals that name a banned header (X-Forwarded-For, X-Real-IP, …),
//     header keys passed to a header accessor (r.Header.Get("Idempotency-Key")),
//     SQL statements that name a table a go-common package owns (whole
//     identifiers in statement position: FROM, INTO, UPDATE, JOIN, TABLE — not a
//     column or a longer table name that merely contains the word),
//   - uses of a banned package member (events.NewMemoryDeduplicator,
//     grpc.NewServer; with OnlyUnder, pgxpool.Pool inside the handler packages),
//   - a route path with a version segment (e.GET("/v1/x", h)): only api-gateway
//     owns API versions,
//   - a string literal that names a Kafka topic or a piece of one ("user.events",
//     ".dlq."): a topic is named only through pkg/events.
//
// One test per service calls it with the service's own exempt list, where every
// line carries a reason. A key is a file (or a dir/), exempt from every rule,
// or a file and ONE rule (ExemptKey: "<file>#<rule name>"), so a file that must
// keep one banned construct is still held to every other rule:
//
//	func TestGoCommonGuards(t *testing.T) {
//		lintguards.Run(t, "../..", lintguards.DefaultRules(), map[string]string{
//			"internal/infrastructure/legacy/proxy.go": "streams a third-party response; moves to egress in #123",
//			lintguards.ExemptKey("cmd/egress-service/main.go", lintguards.VersionSegmentInRoutes()):
//				"network-only fetcher, no gateway mount reaches it",
//		})
//	}
//
// Test files, testdata, vendor and hidden directories are not scanned. A root
// with no non-test .go file at all is an error, not a pass: it is a wrong path.
package lintguards

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Rule is one banned construct.
type Rule struct {
	// Name labels the rule in a failure.
	Name string
	// Message says what to use instead.
	Message string

	// CompositeLiteral, when set, bans `pkg.Type{...}` where pkg is imported
	// from ImportPath (whatever the file calls it).
	CompositeLiteral *TypeRef
	// Strings, when set, bans a string literal equal (case-insensitively) to
	// any of them.
	Strings []string
	// Contains, when set, bans a string literal that contains any of them
	// (case-insensitively). A blunt tool: it also hits a column or a longer name
	// that merely contains the fragment. The table rules use SQLTables instead.
	Contains []string
	// SQLTables, when set, bans an SQL statement that names one of these tables
	// in statement position — directly after FROM, INTO, UPDATE, JOIN, TABLE
	// (also IF [NOT] EXISTS, ONLY, a schema prefix, quotes) or TRUNCATE — as a
	// WHOLE identifier, case-insensitively. An entry ending in "*" is a prefix
	// ("idempotency_*" is any table whose name starts with idempotency_). A
	// column (orders.idempotency_key), a longer table name
	// (conversation_processed_events) and a word inside a message do not match.
	SQLTables []string
	// Matches, when set, bans a string literal that matches it: a shape no fixed
	// list can name (TopicNameLiterals: any Kafka topic name, or a piece of one;
	// InternalHTTPCalls: any internal route).
	Matches *regexp.Regexp
	// Except, when set, lets a literal pass that Matches would ban.
	Except *regexp.Regexp
	// HeaderKeys, when set, bans these header names (case-insensitively) as the
	// key of a header access: the argument of .Get/.Values/.Peek/.Set/.Add/.Del or
	// the index of a .Header[...] map. The same word as a CORS allow-list entry, a
	// config default or an error's field name is not an access and passes; the
	// way to NAME the header is the constant of the package that owns it
	// (idempotency.Header).
	HeaderKeys []string
	// Selector, when set, bans any use of pkg.Name — a call, a type, a value —
	// where pkg is imported from ImportPath.
	Selector *TypeRef
	// RouteVersionSegment, when set, bans a string literal passed straight to a
	// route-registering method (GET POST PUT PATCH DELETE HEAD OPTIONS CONNECT
	// TRACE Any Match Group Add RouteNotFound Static File — Echo's names, matched
	// by method name on any receiver) when one of its path segments is a
	// version, v<number> case-insensitively ("/v1/fetch", "/geo/v2"). An
	// identifier naming a const declared in the same file with a string-literal
	// value (const Prefix = "/seo/v1"; e.Group(Prefix)) is judged by that value.
	// "/v1x", "/:v1" and an absolute URL ("https://host/v1/x", a provider call
	// through a Get method) are not route versions. A path built by
	// concatenation, a variable or a constant from another file is not seen: the
	// rule is a net, not a proof.
	RouteVersionSegment bool
	// OnlyUnder, when set, restricts the rule to files whose root-relative path
	// starts with one of the prefixes (slash-separated, "internal/kafka/"). Empty
	// means everywhere.
	OnlyUnder []string
}

// TypeRef names a type by import path and name.
type TypeRef struct {
	ImportPath string
	Name       string
}

// KafkaWriterLiterals bans a hand-built kafka.Writer: its zero value is
// RequireNone, so a write "succeeds" before any broker answers (SL-01).
func KafkaWriterLiterals() Rule {
	return Rule{
		Name:             "kafka.Writer literal",
		Message:          "build the writer with go-common/pkg/kafkawriter (NewProducer / NewTopicWriter)",
		CompositeLiteral: &TypeRef{ImportPath: "github.com/segmentio/kafka-go", Name: "Writer"},
	}
}

// HTTPClientLiterals bans a hand-built http.Client outside pkg/egress: it would
// call a provider directly, with no egress proxy and often no timeout.
func HTTPClientLiterals() Rule {
	return Rule{
		Name:             "http.Client literal",
		Message:          "use go-common/pkg/egress (HTTPClient / Transport)",
		CompositeLiteral: &TypeRef{ImportPath: "net/http", Name: "Client"},
	}
}

// ClientAddressHeaderLiterals bans naming the headers a client controls and a
// service might believe as its address. The gateway is the single authority and
// writes X-Client-IP (spec §3.3); services read only that, through
// go-common/pkg/clientip.
//
// The list is the address headers of pkg/trustedheaders minus X-Client-IP itself
// (a service naming that is fine — only the helper should READ it, but a literal
// is not worth a false positive); TestClientAddressRuleCoversTrustedHeaders keeps
// the two in step. A service that must name one for a reason (a proxy that
// strips them, a test double) lists the file in its exempt map with that reason.
func ClientAddressHeaderLiterals() Rule {
	return Rule{
		Name:    "client address header",
		Message: "read the client address from X-Client-IP through the go-common helper, never from forwarding headers",
		Strings: []string{
			"X-Forwarded-For", "X-Real-IP", "Forwarded",
			"X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Prefix",
			"X-Original-Forwarded-For",
		},
	}
}

// IdempotencyKeyHeaderLiterals bans reading the Idempotency-Key header by hand:
// pkg/idempotency validates it (pkg/input), scopes it to the caller and the
// endpoint, and stores it in the work's transaction (spec §3.2). Only a literal
// used as a header ACCESS key is banned (r.Header.Get("Idempotency-Key")); the
// same word in a CORS allow-list, a config default or an error field name is not
// a read. Naming the header is what idempotency.Header is for.
func IdempotencyKeyHeaderLiterals() Rule {
	return Rule{
		Name:       "Idempotency-Key header literal",
		Message:    "use go-common/pkg/idempotency (Post/Add + ClaimFor + Claim.Run): it keeps the key in the work's transaction; to name the header use idempotency.Header",
		HeaderKeys: []string{"Idempotency-Key"},
	}
}

// HandRolledIdempotencyTables bans SQL that names an idempotency table: any
// table called idempotency_<something> (a service's own, whatever its shape) and
// common_idempotency_keys, the one pkg/idempotency owns (migration 006 of
// outbox.Migrate). A service that still has its own idempotency_keys table until
// its endpoints move lists the file that uses it in its exempt map, with the
// reason; it drops the table in a migration of its own afterwards. Columns such
// as orders.idempotency_key or chat's client_idempotency_key are not tables and
// are not matched.
func HandRolledIdempotencyTables() Rule {
	return Rule{
		Name:      "hand-rolled idempotency table",
		Message:   "use go-common/pkg/idempotency; a service keeps no idempotency table of its own (an old one stays exempt, with a reason, until it is dropped)",
		SQLTables: []string{"idempotency_*", "common_idempotency_keys"},
	}
}

// HandRolledDeduplicator bans SQL that names a consumer deduplication table:
// events.NewPostgresDeduplicator owns processed_events, and the dispatcher is
// the only thing that writes it, in the handler's transaction.
func HandRolledDeduplicator() Rule {
	return Rule{
		Name:      "hand-rolled deduplicator",
		Message:   "use events.NewPostgresDeduplicator with events.NewDispatcher and events.HandleTx; a service keeps no dedup table of its own",
		SQLTables: []string{"processed_events", "processed_outbox_messages", "processed_messages", "processed_event_ids"},
	}
}

// HandRolledOutbox bans SQL that names outbox_messages: rows are written by
// outbox.Publisher.PublishProto inside the business transaction and read by the
// relay, never by a service's own SQL.
func HandRolledOutbox() Rule {
	return Rule{
		Name:      "hand-rolled outbox access",
		Message:   "publish with outbox.Publisher.PublishProto (in the business transaction); the relay and reaper own the table",
		SQLTables: []string{"outbox_messages"},
	}
}

// OutboxMessageLiterals bans outbox.Message{...}: a row built by hand skips what
// PublishProto guarantees (the actor, the envelope headers, the size limit).
func OutboxMessageLiterals() Rule {
	return Rule{
		Name:             "hand-built outbox row",
		Message:          "publish with outbox.Publisher.PublishProto (PublishProtoOptions.Key sets another Kafka key)",
		CompositeLiteral: &TypeRef{ImportPath: "github.com/STECH-Super-App/go-common/pkg/outbox", Name: "Message"},
	}
}

// MemoryDeduplicator bans events.NewMemoryDeduplicator in non-test code. The
// in-memory deduplicator forgets on restart and gives handlers no transaction;
// it exists for unit tests (whose files this scan skips).
func MemoryDeduplicator() Rule {
	return Rule{
		Name:     "in-memory deduplicator in production code",
		Message:  "use events.NewPostgresDeduplicator; NewMemoryDeduplicator is for _test.go files",
		Selector: &TypeRef{ImportPath: "github.com/STECH-Super-App/go-common/pkg/events", Name: "NewMemoryDeduplicator"},
	}
}

// LegacyEventHandlers bans events.Handle, the handler form that gets no
// transaction (SL-04). It is NOT in DefaultRules: a service adds it to its guard
// test once it has converted its handlers to events.HandleTx, so the old form
// cannot creep back.
func LegacyEventHandlers() Rule {
	return Rule{
		Name:     "legacy event handler form",
		Message:  "register handlers with events.HandleTx: it hands the handler the deduplicator's transaction, so the effect and the processed mark commit together",
		Selector: &TypeRef{ImportPath: "github.com/STECH-Super-App/go-common/pkg/events", Name: "Handle"},
	}
}

// GRPCServers bans a bare grpc.NewServer: grpcopts.NewServer reads who calls,
// logs a refused call with its cause, survives a panic and states typed errors. A
// test server outside a _test.go file is exempted with that reason.
func GRPCServers() Rule {
	return Rule{
		Name:     "hand-built gRPC server",
		Message:  "build it with go-common/pkg/grpcopts.NewServer: it reads and counts who calls, logs failures, recovers panics and maps errors",
		Selector: &TypeRef{ImportPath: "google.golang.org/grpc", Name: "NewServer"},
	}
}

// NoPoolIn bans naming *pgxpool.Pool in the given directories: the packages that
// hold event handlers must write through the transaction the dispatcher hands
// them, never through a pool (that is a second transaction, outside the
// "processed" mark). Not in DefaultRules — the directories are the service's.
//
//	lintguards.NoPoolIn("internal/infrastructure/kafka/")
func NoPoolIn(dirs ...string) Rule {
	return Rule{
		Name:      "pool in an event-handler package",
		Message:   "an event handler writes through the events.Tx it is given, not through a pool",
		Selector:  &TypeRef{ImportPath: "github.com/jackc/pgx/v5/pgxpool", Name: "Pool"},
		OnlyUnder: dirs,
	}
}

// APIVersionHeaderReads bans reaching the API version by hand: the literal
// "X-Api-Version" as the key of a header access, and any use of
// apiversion.Header (spec 2026-11-30 §5.5). A service answers per version only
// through apiversion.Handler, which picks the variant; a handler that read the
// number would grow the per-version if-chain the helper exists to prevent.
// api-gateway, which writes the header, exempts the files that name it.
func APIVersionHeaderReads() Rule {
	return Rule{
		Name:       "API version header read",
		Message:    "a service reaches the API version only through apiversion.Handler; api-gateway names apiversion.Header in a file it exempts",
		HeaderKeys: []string{"X-Api-Version"},
		Selector:   &TypeRef{ImportPath: "github.com/STECH-Super-App/go-common/pkg/apiversion", Name: "Header"},
	}
}

// VersionSegmentInRoutes bans a service route whose path has a v<number>
// segment (see Rule.RouteVersionSegment). The gateway maps /v<N>/<path> to the
// service's <path> and says the version in X-Api-Version; a version in the
// service's own path would be a second, unowned versioning scheme. A route that
// must keep one until it moves (a network-only seam no gateway mount reaches, a
// legacy path with a dated removal) is exempted for this rule alone, with that
// reason: ExemptKey(file, VersionSegmentInRoutes()). A whole-file exemption
// would switch off every other rule for the file too.
func VersionSegmentInRoutes() Rule {
	return Rule{
		Name:                "version segment in a route",
		Message:             "only api-gateway owns API versions; a service route has no v<number> segment (spec 2026-11-30 §5.5)",
		RouteVersionSegment: true,
	}
}

// topicShaped matches a whole Kafka topic name, since every name ends in
// ".events" (the grammar of events.ValidTopicName), and the pieces a name is
// built from: ".events", ".dlq.", ".retry.", "%s.dlq.%s". ".events" ends on a
// word boundary, so ".events_total" (a metric) and ".eventsource" are not
// names; a tier word has a dot on both sides, as in every tier name
// (<topic>.dlq.<group>), so a dotted log event "media.upload_cleanup.retry" is
// not one. A literal with whitespace is prose, never a name: a topic name has
// none, and a log line or an error message that mentions one
// ("order.events consumer enabled") is not wiring.
var topicShaped = regexp.MustCompile(`^\S*(\.events\b|\.(dlq|retry)\.)\S*$`)

// TopicNameLiterals bans naming a Kafka topic in a string literal. A service
// names a topic only with events.TopicName / DLQName / RetryName on an
// eventsv1.Topic constant: dev-setup's drift check (scripts/
// check-kafka-topic-drift.sh) finds the topics a service needs by reading
// exactly those calls. A name written as a literal, or built from pieces, is a
// topic the check cannot see, so a missing dead-letter tier goes unnoticed
// until the consumer stops on its first failed message (Critical Rule 13). A
// name built without any of the pieces (strings.Join of "dlq") is not seen: the
// rule is a net, not a proof.
func TopicNameLiterals() Rule {
	return Rule{
		Name:    "Kafka topic name literal",
		Message: "name the topic with go-common/pkg/events (TopicName / DLQName / RetryName on an eventsv1.Topic constant); the drift check reads only those calls",
		Matches: topicShaped,
	}
}

// internalHTTPShaped matches a whole literal that names an internal HTTP route
// or its address: a path whose first segment is "internal", bare or after
// "scheme://host" or format verbs ("%s/internal/%s", "%s:%d/internal/x"), and an
// environment name ending in _INTERNAL_URL. An import path or a deeper segment
// ("/x/internal/y") has neither prefix, and text with whitespace is prose.
var internalHTTPShaped = regexp.MustCompile(
	`^(?:(?:(?:(?:[a-zA-Z][a-zA-Z0-9+.-]*|%s)://[^/\s]*|(?:%[sv](?::(?:%[sd]|[0-9]+))?)+)?/internal(?:[/?]\S*)?)` +
		`|[A-Z0-9_]*_INTERNAL_URL)$`)

// centrifugoRoute matches a route on which Centrifugo asks chat-service.
// Centrifugo is an interface for the apps, like api-gateway, not one of our
// services, so its calls stay HTTP (owner decision, 30.12.2026). The same path
// behind a host is one of our services calling, and stays banned.
var centrifugoRoute = regexp.MustCompile(`^/internal/centrifugo(?:/\S*)?$`)

// InternalHTTPCalls bans the literals of a service-to-service HTTP call: an
// "/internal/..." route or address and a *_INTERNAL_URL setting. Services call
// each other over gRPC only (owner decision, 28.12.2026); the routes Centrifugo
// asks are no such call and pass. A file that names an internal route for another
// reason (api-gateway refuses them) is exempted with that reason. A path joined
// from bare words is not seen: a net, not a proof.
func InternalHTTPCalls() Rule {
	return Rule{
		Name:    "internal HTTP call",
		Message: "services call each other over gRPC; add an RPC to proto-contracts",
		Matches: internalHTTPShaped,
		Except:  centrifugoRoute,
	}
}

// DefaultRules is every rule above that needs no per-service input and no
// finished migration: LegacyEventHandlers and NoPoolIn are opt-in.
func DefaultRules() []Rule {
	return []Rule{
		KafkaWriterLiterals(), HTTPClientLiterals(), ClientAddressHeaderLiterals(),
		IdempotencyKeyHeaderLiterals(), HandRolledIdempotencyTables(),
		HandRolledDeduplicator(), HandRolledOutbox(), OutboxMessageLiterals(), MemoryDeduplicator(),
		APIVersionHeaderReads(), VersionSegmentInRoutes(), TopicNameLiterals(), InternalHTTPCalls(),
		GRPCServers(),
	}
}

// Violation is one banned use.
type Violation struct {
	Rule string
	File string // slash-separated, relative to the scanned root
	Line int
}

func (v Violation) String() string { return fmt.Sprintf("%s:%d: %s", v.File, v.Line, v.Rule) }

// ruleSeparator joins a path and a rule's Name in an exempt key that exempts
// the path from that one rule (see Scan and ExemptKey).
const ruleSeparator = "#"

// ExemptKey returns the exempt-map key that exempts path — a root-relative
// file, or a directory written with a trailing slash — from rule alone:
// path + "#" + rule.Name. Every other rule still scans the path.
//
//	lintguards.ExemptKey("cmd/egress-service/main.go", lintguards.VersionSegmentInRoutes()):
//		"network-only fetcher, no gateway mount reaches it",
func ExemptKey(path string, rule Rule) string { return path + ruleSeparator + rule.Name }

// Scan parses every non-test .go file under root and returns the violations of
// rules, minus the exempt ones. exempt maps a key to the REASON for it; Scan
// returns an error for an empty reason, so an exemption cannot be silent. A key
// is a root-relative path — a file, or a directory written with a trailing
// slash — and takes one of two forms:
//
//   - "<path>" exempts the path from EVERY rule (the file is not even parsed);
//   - "<path>#<rule name>" (ExemptKey) exempts it from that one rule only, so a
//     file that must keep one banned construct is still held to every other
//     rule. The key ends with "#" and the rule's Name exactly as Rule.Name
//     spells it, and the rule must be one of rules: a misspelt or stale name is
//     an error, not an exemption that silently matches nothing. A Name may
//     itself hold "#" (the rule is found by matching the key's end against
//     each scanned Name, the longest first), so ExemptKey works for every rule.
//
// A key therefore never names a whole-file path that contains "#".
func Scan(root string, rules []Rule, exempt map[string]string) ([]Violation, error) {
	ex, exErr := parseExempt(rules, exempt)
	if exErr != nil {
		return nil, exErr
	}

	var out []Violation
	var goFiles int
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		goFiles++
		if ex.wholeFile(rel) {
			return nil
		}
		file, parseErr := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			return fmt.Errorf("lintguards: parse %s: %w", rel, parseErr)
		}
		out = append(out, scanFile(fset, file, rel, ex.withoutExemptRules(rel, applicable(rules, rel)))...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if goFiles == 0 {
		// A guard that scans nothing is green for ever: a wrong relative path
		// (the test moved, the service's layout changed) must fail loudly.
		return nil, fmt.Errorf("lintguards: no non-test .go file under %q: the root is wrong, and a scan of nothing proves nothing", root)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

// Run is Scan for a test: it fails t with every violation and its rule's
// message.
func Run(t testing.TB, root string, rules []Rule, exempt map[string]string) {
	t.Helper()
	violations, err := Scan(root, rules, exempt)
	if err != nil {
		t.Fatal(err)
	}
	msgs := map[string]string{}
	for _, r := range rules {
		msgs[r.Name] = r.Message
	}
	for _, v := range violations {
		t.Errorf("%s — %s (or exempt the file from this rule alone, with a reason: key lintguards.ExemptKey(%q, <the rule named %q>))", v, msgs[v.Rule], v.File, v.Rule)
	}
}

// exemptions is the parsed exempt map of Scan.
type exemptions struct {
	all    []string            // paths exempt from every rule
	byRule map[string][]string // rule name -> paths exempt from that rule
}

// parseExempt checks every entry of exempt (in key order, so the first error
// is the same on every run) and splits the two key forms apart.
func parseExempt(rules []Rule, exempt map[string]string) (exemptions, error) {
	names := make(map[string]bool, len(rules))
	for _, r := range rules {
		names[r.Name] = true
	}
	keys := make([]string, 0, len(exempt))
	for k := range exempt {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	ex := exemptions{byRule: map[string][]string{}}
	for _, key := range keys {
		if strings.TrimSpace(exempt[key]) == "" {
			return exemptions{}, fmt.Errorf("lintguards: exempt entry %q has no reason", key)
		}
		if !strings.Contains(key, ruleSeparator) {
			ex.all = append(ex.all, key)
			continue
		}
		p, rule, ok := splitRuleKey(key, names)
		if p == "" {
			return exemptions{}, fmt.Errorf("lintguards: exempt entry %q has no path before %q", key, ruleSeparator)
		}
		if !ok {
			return exemptions{}, fmt.Errorf("lintguards: exempt entry %q names rule %q, which is not one of the rules scanned (spell it as Rule.Name does, or build the key with ExemptKey)", key, rule)
		}
		ex.byRule[rule] = append(ex.byRule[rule], p)
	}
	return ex, nil
}

// splitRuleKey splits a rule-scoped key into its path and rule name. The rule
// is a scanned Rule.Name that the key ends with, right after a "#". A Name may
// itself hold "#", so every "#" is tried from the left and the first split
// that names a scanned rule wins: the longest name, which is the one ExemptKey
// joined. Without "#" in any Name this is the split at the last "#", as it
// always was. When no split names a scanned rule, ok is false and path and
// rule are the split at the last "#", for the error.
func splitRuleKey(key string, names map[string]bool) (path, rule string, ok bool) {
	for i := 0; i < len(key); i++ {
		j := strings.Index(key[i:], ruleSeparator)
		if j < 0 {
			break
		}
		i += j
		if r := key[i+len(ruleSeparator):]; names[r] {
			return key[:i], r, true
		}
	}
	i := strings.LastIndex(key, ruleSeparator)
	return key[:i], key[i+len(ruleSeparator):], false
}

// wholeFile reports whether the file at rel is exempt from every rule.
func (ex exemptions) wholeFile(rel string) bool { return matchesAnyPath(rel, ex.all) }

// withoutExemptRules drops the rules the file at rel is exempt from by name.
// Rules are told apart by Name, as violations are.
func (ex exemptions) withoutExemptRules(rel string, rules []Rule) []Rule {
	if len(ex.byRule) == 0 {
		return rules
	}
	out := make([]Rule, 0, len(rules))
	for _, r := range rules {
		if !matchesAnyPath(rel, ex.byRule[r.Name]) {
			out = append(out, r)
		}
	}
	return out
}

// applicable keeps the rules that apply to the file at rel.
func applicable(rules []Rule, rel string) []Rule {
	var out []Rule
	for _, r := range rules {
		if len(r.OnlyUnder) == 0 {
			out = append(out, r)
			continue
		}
		for _, prefix := range r.OnlyUnder {
			if strings.HasPrefix(rel, prefix) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func skipDir(name string) bool {
	return name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// matchesAnyPath reports whether rel is one of paths, or lies under one written
// with a trailing slash.
func matchesAnyPath(rel string, paths []string) bool {
	for _, p := range paths {
		if rel == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(rel, p)) {
			return true
		}
	}
	return false
}

func scanFile(fset *token.FileSet, file *ast.File, rel string, rules []Rule) []Violation {
	// local import name -> import path, so `kf "github.com/segmentio/kafka-go"`
	// is seen as kafka-go and a variable that happens to be called `kafka` is not.
	imports := map[string]string{}
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if p == "github.com/segmentio/kafka-go" {
			name = "kafka"
		}
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = p
	}

	sc := &fileScan{fset: fset, rel: rel, rules: rules, imports: imports, consts: stringConsts(file)}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			sc.compositeLit(n)
		case *ast.CallExpr:
			sc.call(n)
		case *ast.IndexExpr:
			sc.index(n)
		case *ast.SelectorExpr:
			sc.selector(n)
		case *ast.BasicLit:
			sc.basicLit(n)
		}
		return true
	})
	return sc.out
}

// fileScan holds what the node checks of one file share.
type fileScan struct {
	fset    *token.FileSet
	rel     string
	rules   []Rule
	imports map[string]string
	consts  map[string]string // same-file const name -> string-literal value
	out     []Violation
}

// stringConsts returns every const of the file, at any level, whose value is a
// string literal. A local that shadows the name is not told apart: a route
// prefix constant is not a name anyone reuses for something else.
func stringConsts(file *ast.File) map[string]string {
	out := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		gen, ok := n.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			return true
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if v, ok := stringLiteral(vs.Values[i]); ok {
					out[name.Name] = v
				}
			}
		}
		return true
	})
	return out
}

func (s *fileScan) add(rule string, pos token.Pos) {
	s.out = append(s.out, Violation{Rule: rule, File: s.rel, Line: s.fset.Position(pos).Line})
}

// compositeLit: `pkg.Type{...}` of a banned type.
func (s *fileScan) compositeLit(n *ast.CompositeLit) {
	sel, ok := n.Type.(*ast.SelectorExpr)
	if !ok {
		return
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return
	}
	for _, r := range s.rules {
		if r.CompositeLiteral != nil && sel.Sel.Name == r.CompositeLiteral.Name &&
			s.imports[pkg.Name] == r.CompositeLiteral.ImportPath {
			s.add(r.Name, n.Pos())
		}
	}
}

// call: a banned header name as the key of .Get/.Values/.Peek/.Set/.Add/.Del,
// and a version segment in the path of a route registration. Get and Add are
// both: each check runs on its own.
func (s *fileScan) call(n *ast.CallExpr) {
	sel, ok := n.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	if headerAccessors[sel.Sel.Name] {
		for _, arg := range n.Args {
			s.headerKey(arg)
		}
	}
	if routeMethods[sel.Sel.Name] {
		for _, arg := range n.Args {
			s.routePath(arg)
		}
	}
}

// routePath: a route path with a version segment — a literal, or a same-file
// string constant.
func (s *fileScan) routePath(e ast.Expr) {
	lit, ok := stringLiteral(e)
	if !ok {
		if id, isIdent := e.(*ast.Ident); isIdent {
			lit, ok = s.consts[id.Name]
		}
	}
	if !ok || !hasVersionSegment(lit) {
		return
	}
	for _, r := range s.rules {
		if r.RouteVersionSegment {
			s.add(r.Name, e.Pos())
		}
	}
}

// index: a banned header name as the key of a `.Header[...]` map access.
func (s *fileScan) index(n *ast.IndexExpr) {
	if sel, ok := n.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Header" {
		s.headerKey(n.Index)
	}
}

func (s *fileScan) headerKey(e ast.Expr) {
	lit, ok := stringLiteral(e)
	if !ok {
		return
	}
	for _, r := range s.rules {
		if matchesAny(lit, r.HeaderKeys) {
			s.add(r.Name, e.Pos())
		}
	}
}

// selector: a use of a banned package member.
func (s *fileScan) selector(n *ast.SelectorExpr) {
	pkg, ok := n.X.(*ast.Ident)
	if !ok {
		return
	}
	for _, r := range s.rules {
		if r.Selector != nil && n.Sel.Name == r.Selector.Name && s.imports[pkg.Name] == r.Selector.ImportPath {
			s.add(r.Name, n.Pos())
		}
	}
}

// basicLit: a banned string, fragment or SQL table.
func (s *fileScan) basicLit(n *ast.BasicLit) {
	val, ok := stringLiteral(n)
	if !ok {
		return
	}
	lower := strings.ToLower(val)
	for _, r := range s.rules {
		if matchesAny(val, r.Strings) {
			s.add(r.Name, n.Pos())
		}
		for _, frag := range r.Contains {
			if strings.Contains(lower, strings.ToLower(frag)) {
				s.add(r.Name, n.Pos())
				break
			}
		}
		if len(r.SQLTables) > 0 && sqlNamesTable(val, r.SQLTables) {
			s.add(r.Name, n.Pos())
		}
		if r.Matches != nil && r.Matches.MatchString(val) && (r.Except == nil || !r.Except.MatchString(val)) {
			s.add(r.Name, n.Pos())
		}
	}
}

// headerAccessors are the method names that read or write a header by key.
var headerAccessors = map[string]bool{"Get": true, "Values": true, "Peek": true, "Set": true, "Add": true, "Del": true}

// routeMethods are the method names that register a route or a route prefix
// (Echo's: on *echo.Echo, *echo.Group and the idempotency wrappers' names alike).
var routeMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true,
	"OPTIONS": true, "CONNECT": true, "TRACE": true, "Any": true, "Match": true,
	"Group": true, "Add": true, "RouteNotFound": true, "Static": true, "File": true,
}

var versionSegment = regexp.MustCompile(`(?i)^v[0-9]+$`)

// hasVersionSegment reports whether the path has a v<number> segment. An
// absolute URL is a call to somewhere else, never a route of this service.
func hasVersionSegment(p string) bool {
	if strings.Contains(p, "://") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if versionSegment.MatchString(seg) {
			return true
		}
	}
	return false
}

// stringLiteral returns the value of a string literal expression.
func stringLiteral(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	return v, err == nil
}

func matchesAny(val string, names []string) bool {
	for _, n := range names {
		if strings.EqualFold(val, n) {
			return true
		}
	}
	return false
}

var sqlTableRegexps sync.Map // joined tables -> *regexp.Regexp

// sqlNamesTable reports whether the SQL text names one of tables in statement
// position (see Rule.SQLTables).
func sqlNamesTable(sql string, tables []string) bool {
	key := strings.Join(tables, "|")
	re, ok := sqlTableRegexps.Load(key)
	if !ok {
		alts := make([]string, len(tables))
		for i, t := range tables {
			if prefix, isPrefix := strings.CutSuffix(t, "*"); isPrefix {
				alts[i] = regexp.QuoteMeta(prefix) + `[a-z0-9_$]*`
			} else {
				alts[i] = regexp.QuoteMeta(t)
			}
		}
		// keyword, optional ONLY / IF [NOT] EXISTS, optional "schema"., then the
		// whole identifier (optionally quoted) and a non-identifier character.
		pattern := `(?i)\b(?:from|into|update|join|table|truncate)\s+(?:only\s+)?(?:if\s+(?:not\s+)?exists\s+)?` +
			`(?:"?[a-z0-9_$]+"?\.)?"?(?:` + strings.Join(alts, "|") + `)"?(?:[^a-z0-9_$]|$)`
		re, _ = sqlTableRegexps.LoadOrStore(key, regexp.MustCompile(pattern))
	}
	return re.(*regexp.Regexp).MatchString(sql)
}
