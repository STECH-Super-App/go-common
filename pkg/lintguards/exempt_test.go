package lintguards_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/STECH-Super-App/go-common/pkg/lintguards"
)

// egressMain is egress-service's cmd/egress-service/main.go in miniature
// (egress-service#7): its network-only /v1/fetch route trips
// VersionSegmentInRoutes, and the two lines after it are what every other rule
// must still see in the same file.
const egressMain = `package main

import (
	"net/http"

	"github.com/labstack/echo/v4"
)

func routes(e *echo.Echo, h echo.HandlerFunc) {
	e.POST("/v1/fetch", h)
	_ = &http.Client{}
	_ = "X-Real-IP"
}
`

func scanStrings(t *testing.T, root string, exempt map[string]string) []string {
	t.Helper()
	vs, err := lintguards.Scan(root, lintguards.DefaultRules(), exempt)
	require.NoError(t, err)
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.String()
	}
	return out
}

// go-common#152: an exempt key "<path>#<rule name>" switches off that one rule
// for the path; every other rule still scans the file.
func TestScan_ARuleScopedExemptionCoversOnlyItsRule(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)
	all := []string{
		"cmd/egress-service/main.go:10: version segment in a route",
		"cmd/egress-service/main.go:11: http.Client literal",
		"cmd/egress-service/main.go:12: client address header",
	}
	require.Equal(t, all, scanStrings(t, root, nil), "the control: all three rules fire")

	for name, tc := range map[string]struct {
		key  string
		want []string
	}{
		"the version rule": {"cmd/egress-service/main.go#version segment in a route", all[1:]},
		"the client rule":  {"cmd/egress-service/main.go#http.Client literal", []string{all[0], all[2]}},
		"a directory":      {"cmd/#version segment in a route", all[1:]},
		"another file":     {"cmd/other.go#version segment in a route", all},
		"a sibling prefix": {"cmd/egress#version segment in a route", all},
	} {
		t.Run(name, func(t *testing.T) {
			got := scanStrings(t, root, map[string]string{tc.key: "network-only fetcher, no gateway mount reaches it"})
			assert.Equal(t, tc.want, got)
		})
	}
}

// Two rule-scoped keys on one file add up; a whole-file key beside them still
// switches everything off, exactly as before.
func TestScan_RuleScopedExemptionsCombine(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)

	got := scanStrings(t, root, map[string]string{
		"cmd/egress-service/main.go#version segment in a route": "network-only fetcher",
		"cmd/egress-service/main.go#client address header":      "a test double",
	})
	assert.Equal(t, []string{"cmd/egress-service/main.go:11: http.Client literal"}, got)

	got = scanStrings(t, root, map[string]string{
		"cmd/egress-service/main.go#version segment in a route": "network-only fetcher",
		"cmd/egress-service/main.go":                            "the whole file, every rule",
	})
	assert.Empty(t, got)
}

// The per-file form is unchanged: a key with no "#" exempts the file (or the
// dir/) from every rule, including the rules it was never written for.
func TestScan_APerFileExemptionStillCoversEveryRule(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)
	write(t, root, "internal/ok.go", "package internal\n")

	assert.Empty(t, scanStrings(t, root, map[string]string{"cmd/egress-service/main.go": "reason"}))
	assert.Empty(t, scanStrings(t, root, map[string]string{"cmd/": "reason"}))
}

// A rule-scoped key needs a reason like any other key, a path before the "#"
// and the name of one of the rules being scanned after it: a misspelt or
// stale rule name would otherwise exempt nothing and say nothing.
func TestScan_ABadRuleScopedExemptionIsRefused(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)

	for name, tc := range map[string]struct {
		key, reason, wantErr string
	}{
		"no reason":          {"cmd/egress-service/main.go#version segment in a route", " \t", "no reason"},
		"no path":            {"#version segment in a route", "reason", "no path"},
		"no rule":            {"cmd/egress-service/main.go#", "reason", "is not one of the rules scanned"},
		"misspelt rule":      {"cmd/egress-service/main.go#version segment in route", "reason", "is not one of the rules scanned"},
		"rule not scanned":   {"cmd/egress-service/main.go#legacy event handler form", "reason", "is not one of the rules scanned"},
		"rule in wrong case": {"cmd/egress-service/main.go#Version Segment In A Route", "reason", "is not one of the rules scanned"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := lintguards.Scan(root, lintguards.DefaultRules(), map[string]string{tc.key: tc.reason})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), tc.key, "the error names the entry")
		})
	}
}

// The rule is the scanned Rule.Name the key ends with, so a path may itself
// hold a "#".
func TestScan_APathMayHoldAHash(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/a#b/main.go", egressMain)

	got := scanStrings(t, root, map[string]string{"cmd/a#b/main.go#version segment in a route": "reason"})
	assert.Len(t, got, 2)
	assert.NotContains(t, got, "cmd/a#b/main.go:10: version segment in a route")
}

// ExemptKey builds the same key from the rule itself, so a consumer's key
// follows a renamed rule instead of turning into an error at the next bump.
// This is exactly egress-service#7's exemption.
func TestExemptKey_IsTheRuleScopedKey(t *testing.T) {
	rule := lintguards.VersionSegmentInRoutes()
	assert.Equal(t, "cmd/egress-service/main.go#version segment in a route",
		lintguards.ExemptKey("cmd/egress-service/main.go", rule))
	assert.Equal(t, "internal/legacy/#version segment in a route", lintguards.ExemptKey("internal/legacy/", rule))

	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)
	got := scanStrings(t, root, map[string]string{
		lintguards.ExemptKey("cmd/egress-service/main.go", rule): "network-only fetcher, no gateway mount reaches it",
	})
	assert.Equal(t, []string{
		"cmd/egress-service/main.go:11: http.Client literal",
		"cmd/egress-service/main.go:12: client address header",
	}, got)
}

// The rule-scoped key also applies to an opt-in rule, when it is scanned, and
// to a rule a service defines itself.
func TestScan_RuleScopedExemptionOfAnOptInAndACustomRule(t *testing.T) {
	root := t.TempDir()
	write(t, root, "internal/kafka/handler.go", `package kafka

import "github.com/jackc/pgx/v5/pgxpool"

var _ *pgxpool.Pool

var _ = "legacy-word"
`)
	custom := lintguards.Rule{Name: "legacy word", Message: "say it differently", Strings: []string{"legacy-word"}}
	rules := []lintguards.Rule{lintguards.NoPoolIn("internal/kafka/"), custom}

	vs, err := lintguards.Scan(root, rules, nil)
	require.NoError(t, err)
	require.Len(t, vs, 2, "the control: both rules fire")

	vs, err = lintguards.Scan(root, rules, map[string]string{
		lintguards.ExemptKey("internal/kafka/", lintguards.NoPoolIn()): "the pool is the reaper's, not a handler's",
	})
	require.NoError(t, err)
	require.Len(t, vs, 1)
	assert.Equal(t, "internal/kafka/handler.go:7: legacy word", vs[0].String())

	vs, err = lintguards.Scan(root, rules, map[string]string{
		lintguards.ExemptKey("internal/kafka/handler.go", custom): "reason",
	})
	require.NoError(t, err)
	require.Len(t, vs, 1)
	assert.Equal(t, "pool in an event-handler package", vs[0].Rule)
}

// A rule's Name may hold "#": ExemptKey still exempts exactly that rule, even
// when another scanned rule is named like the end of it.
func TestScan_ARuleWhoseNameHoldsAHashCanBeExempted(t *testing.T) {
	root := t.TempDir()
	write(t, root, "internal/f.go", `package internal

var _ = "word-two"

var _ = "two"
`)
	hashed := lintguards.Rule{Name: "word#2", Message: "say it differently", Strings: []string{"word-two"}}
	tail := lintguards.Rule{Name: "2", Message: "say it differently", Strings: []string{"two"}}

	rulesOf := func(vs []lintguards.Violation) []string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = v.Rule
		}
		return out
	}
	scan := func(rules []lintguards.Rule, key string) []string {
		t.Helper()
		vs, err := lintguards.Scan(root, rules, map[string]string{key: "reason"})
		require.NoError(t, err)
		return rulesOf(vs)
	}
	both := []lintguards.Rule{hashed, tail}

	vs, err := lintguards.Scan(root, both, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"word#2", "2"}, rulesOf(vs), "the control: both rules fire")

	assert.Equal(t, []string{"2"}, scan(both, lintguards.ExemptKey("internal/f.go", hashed)), "the hashed rule alone")
	assert.Equal(t, []string{"word#2"}, scan(both, lintguards.ExemptKey("internal/f.go", tail)), "the other rule alone")
	assert.Empty(t, scan([]lintguards.Rule{hashed}, lintguards.ExemptKey("internal/f.go", hashed)), "with no rule named like its end")
	assert.Equal(t, []string{"2"}, scan(both, lintguards.ExemptKey("internal/", hashed)), "a directory")
}

// Run's failure tells the developer to build the narrow key with ExemptKey,
// so the exemption copied out of the failure follows a renamed rule.
func TestRun_TheFailureSuggestsExemptKey(t *testing.T) {
	root := t.TempDir()
	write(t, root, "cmd/egress-service/main.go", egressMain)

	rec := &recordingTB{TB: t}
	lintguards.Run(rec, root, []lintguards.Rule{lintguards.VersionSegmentInRoutes()}, nil)

	require.Len(t, rec.errors, 1)
	assert.Contains(t, rec.errors[0], "cmd/egress-service/main.go:10: version segment in a route")
	assert.Contains(t, rec.errors[0], `lintguards.ExemptKey("cmd/egress-service/main.go", <the rule named "version segment in a route">)`)
}

// recordingTB keeps Run's Errorf calls instead of failing the test.
type recordingTB struct {
	testing.TB
	errors []string
}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingTB) Helper() {}
