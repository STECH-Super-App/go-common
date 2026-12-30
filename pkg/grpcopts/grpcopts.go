// Package grpcopts builds every gRPC client (NewClient) and server (NewServer) of
// the fleet, so every service configures its channels the same way, every call
// says who makes it, and the reasoning lives in one place instead of a dozen
// copies.
package grpcopts

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/resolver"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
	"github.com/STECH-Super-App/go-common/pkg/requestid"
)

// EnvClientIdleTimeout is the environment variable that drives ClientIdleTimeoutFromEnv.
const EnvClientIdleTimeout = "GRPC_CLIENT_IDLE_TIMEOUT"

// DefaultClientIdleTimeout mirrors grpc-go's own default (dialoptions.go:
// `idleTimeout: 30 * time.Minute`). It is repeated here so an unset environment
// behaves exactly as it did before this package existed — adopting grpcopts is
// a no-op until an environment opts in.
const DefaultClientIdleTimeout = 30 * time.Minute

// ClientIdleTimeout configures how long a channel may sit without RPCs before
// grpc-go tears it down. Pass 0 to disable idling entirely.
//
// Only exactly 0 disables idling: grpc-go takes a negative duration as an
// already-expired timer, so the channel would idle after every RPC and the next
// call would pay a full reconnect. A negative d is therefore treated as a typo
// and falls back to DefaultClientIdleTimeout, the same as a negative
// GRPC_CLIENT_IDLE_TIMEOUT does (go-common#93).
//
// # Why this is a house standard rather than a per-service detail
//
// After the idle timeout a channel enters idle mode and shuts down its
// transport, name resolver and load balancer. Nothing is broken by that on its
// own. The cost lands on the NEXT RPC, which must rebuild all of it —
// re-resolve DNS, reopen TCP, redo the HTTP/2 handshake — and it does so INSIDE
// the caller's per-call deadline. Ours are typically 3 seconds.
//
// On a busy path the channel never idles and none of this is observable. On a
// rare path it is the normal case, and the first caller after a quiet spell
// pays the whole reconnection out of their deadline. That is not hypothetical:
// organisation-service's admin-transfer initiate returned DeadlineExceeded at
// exactly 3.000s on a service whose p50 was 4ms, on the first attempt after a
// 565-minute gap in traffic — 19x the idle timeout. The failure looked like a
// dependency outage and was not one.
//
// The paths most likely to break are therefore the ones exercised least, which
// is also where the failure is hardest to reproduce and easiest to misdiagnose.
//
// # Why no keepalive ping is ever sent
//
// The instinct is to pair this with keepalive pings. Do not, without changing
// the servers first. gRPC servers default to EnforcementPolicy.MinTime of 5
// minutes with PermitWithoutStream false, and no server in this fleet overrides
// it. A client pinging an idle connection more often than that is answered with
// GOAWAY "too_many_pings" and the connection is closed — destroying precisely
// the idle connections keepalive was meant to preserve. Keepalive needs a
// server-side EnforcementPolicy to exist first; until then, holding the channel
// open is the whole of the fix. (lostPeer switches keepalive on for its side
// effect only, with an interval that never comes.)
func ClientIdleTimeout(d time.Duration) grpc.DialOption {
	return grpc.WithIdleTimeout(normaliseIdleTimeout(d))
}

// normaliseIdleTimeout is the one place a negative idle timeout becomes the
// default, so the exported door and the environment door cannot disagree.
func normaliseIdleTimeout(d time.Duration) time.Duration {
	if d < 0 {
		return DefaultClientIdleTimeout
	}
	return d
}

// ClientIdleTimeoutFromEnv reads GRPC_CLIENT_IDLE_TIMEOUT and returns the
// matching dial option, falling back to DefaultClientIdleTimeout when the
// variable is unset or unparseable.
//
// An unparseable value falls back rather than failing: a typo must not take a
// service down at boot. It also must not silently disable idling — the fallback
// is the conservative default, not 0. The trade-off is that the fallback is
// silent, so a misspelled duration looks like the knob is simply not working.
// Services that prefer to surface it should parse it in their own config layer
// and pass ClientIdleTimeout explicitly.
func ClientIdleTimeoutFromEnv() grpc.DialOption {
	return ClientIdleTimeout(clientIdleTimeoutFromEnv())
}

func clientIdleTimeoutFromEnv() time.Duration {
	raw, ok := os.LookupEnv(EnvClientIdleTimeout)
	if !ok || raw == "" {
		return DefaultClientIdleTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return DefaultClientIdleTimeout
	}
	return normaliseIdleTimeout(d)
}

// EnvClientCallTimeout is the environment variable that drives
// DefaultCallTimeoutFromEnv.
const EnvClientCallTimeout = "GRPC_CLIENT_CALL_TIMEOUT"

// DefaultClientCallTimeout is the per-call bound DefaultCallTimeoutFromEnv
// applies when the environment says nothing. It is a ceiling for calls that
// forgot their own deadline, not a target: a call that sets a deadline keeps it.
const DefaultClientCallTimeout = 10 * time.Second

// UnaryTimeoutInterceptor returns a client interceptor that gives a unary call
// a deadline of d when — and only when — its context has none. A caller's own
// deadline, shorter or longer, is never touched, so adopting the default cannot
// shorten a call a service deliberately allowed to run long. A non-positive d
// makes the interceptor a pass-through.
//
// Why: without it a client call whose context carries no deadline waits for as
// long as the server (or the network) does, and unbounded calls keep turning up
// in individual services (SL-30). Streams are left alone — a long-lived stream
// is legitimate.
func UnaryTimeoutInterceptor(d time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if d <= 0 {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		if _, has := ctx.Deadline(); has {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		ctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// DefaultCallTimeout is the dial option form of UnaryTimeoutInterceptor:
//
//	conn, err := grpc.NewClient(addr, grpcopts.ClientIdleTimeoutFromEnv(), grpcopts.DefaultCallTimeoutFromEnv())
func DefaultCallTimeout(d time.Duration) grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(UnaryTimeoutInterceptor(d))
}

// DefaultCallTimeoutFromEnv reads GRPC_CLIENT_CALL_TIMEOUT and returns the
// matching DefaultCallTimeout option, falling back to DefaultClientCallTimeout
// when the variable is unset, empty or unparseable. An explicit "0s" turns the
// default off. Like ClientIdleTimeoutFromEnv, a typo falls back to the safe
// value rather than failing the boot or silently removing the bound.
func DefaultCallTimeoutFromEnv() grpc.DialOption {
	return DefaultCallTimeout(callTimeoutFromEnv())
}

func callTimeoutFromEnv() time.Duration {
	raw, ok := os.LookupEnv(EnvClientCallTimeout)
	if !ok || raw == "" {
		return DefaultClientCallTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return DefaultClientCallTimeout
	}
	return d
}

// reconnect is how soon a client notices that a service is back. grpc-go waits up
// to two minutes between its attempts and fails every call meanwhile; our
// services are one hop away, so an attempt costs nothing.
var reconnect = grpc.ConnectParams{
	Backoff: backoff.Config{
		BaseDelay:  200 * time.Millisecond,
		Multiplier: backoff.DefaultConfig.Multiplier,
		Jitter:     backoff.DefaultConfig.Jitter,
		MaxDelay:   2 * time.Second,
	},
	MinConnectTimeout: 5 * time.Second,
}

// lookUpPerAttempt makes every connection attempt look the name up itself.
// grpc-go's own lookup follows a schedule that reconnect does not reach: once the
// cluster DNS has failed, it asks again up to two minutes later.
func lookUpPerAttempt(target string) string {
	if u, err := url.Parse(target); err == nil && resolver.Get(u.Scheme) != nil {
		return target // says itself how to look it up
	}
	return "passthrough:///" + target
}

// lostPeer gives a connection up when sent bytes stay unacknowledged for
// Timeout. A server that vanishes without closing (a lost node) would otherwise
// keep the client's one connection, and every call on it, failing for about 15
// minutes. grpc-go sets that kernel limit only together with keepalive. A ping
// goes out only while a call is open and Time has passed in silence, so with
// calls of seconds there is none for a server to object to.
var lostPeer = keepalive.ClientParameters{Time: 10 * time.Minute, Timeout: 20 * time.Second}

// EnvClientActorMissing says what a client does with a call from a context that
// does not say who acts (pkg/actor lists where it comes from): "count" (the
// default) sends it all the same, "refuse" fails it with ReasonActorMissing. Both
// increment grpc_client_actor_missing_total. The local stack refuses, so that a
// forgotten job name shows in the tests; where real clients are, no page may fail
// over a name in a log.
const EnvClientActorMissing = "GRPC_CLIENT_ACTOR_MISSING"

func refuseMissingActor() bool {
	switch v := os.Getenv(EnvClientActorMissing); v {
	case "", "count":
		return false
	case "refuse":
		return true
	default:
		panic("grpcopts: " + EnvClientActorMissing + ` must be "count" or "refuse", got "` + v + `"`)
	}
}

// requireActor counts a call that does not say who acts, and fails it when refuse
// is set.
func requireActor(refuse bool) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := actor.From(ctx); !ok && !actor.IsVisitor(ctx) {
			metrics.GRPCClientActorMissing.WithLabelValues(splitMethod(method)...).Inc()
			if refuse {
				return commonErrors.New(http.StatusInternalServerError).
					Reason(ReasonActorMissing).
					Message("grpc: " + method + " called from a context that does not say who acts").
					Build()
			}
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// splitMethod turns "/package.Service/Method" into its two metric labels.
func splitMethod(full string) []string {
	return []string{strings.TrimPrefix(path.Dir(full), "/"), path.Base(full)}
}

// openingStream runs a unary client interceptor around the opening of a stream.
// Only for one that prepares the context or refuses the call: it is done before
// the first message goes out.
func openingStream(prepare grpc.UnaryClientInterceptor) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string,
		streamer grpc.Streamer, opts ...grpc.CallOption) (stream grpc.ClientStream, err error) {
		err = prepare(ctx, method, nil, nil, cc, func(ctx context.Context, _ string, _, _ any,
			_ *grpc.ClientConn, opts ...grpc.CallOption) error {
			var openErr error
			stream, openErr = streamer(ctx, desc, cc, method, opts...)
			return openErr
		}, opts...)
		return stream, err
	}
}

const (
	// ReasonDialFailed is the Reason of the error NewClient returns.
	ReasonDialFailed = "COMMON_GRPC_DIAL_FAILED"
	// ReasonActorMissing is the Reason of a call refused because its context does
	// not say who acts (EnvClientActorMissing).
	ReasonActorMissing = "COMMON_GRPC_ACTOR_MISSING"
)

// NewClient is the fleet's one gRPC client constructor: grpc.NewClient with the
// house defaults already applied — the idle timeout (ClientIdleTimeoutFromEnv),
// the default per-call deadline (DefaultCallTimeoutFromEnv), quick recovery after
// an outage (reconnect, lookUpPerAttempt, lostPeer) and no proxy — followed by the
// caller's own options, which win where they overlap. It adds no transport
// credentials: pass grpc.WithTransportCredentials as before.
//
// Every call, a stream too, says who makes it: the name of this service, who acts
// (actor.UnaryClientInterceptor; a context that does not say: EnvClientActorMissing)
// and the request id (requestid.ClientInterceptor).
//
// .golangci.strict.yml bans a bare grpc.NewClient / grpc.Dial outside this
// package, so a service cannot dial a channel that waits forever.
//
// A failure is a typed 500 (Critical Rule 7) with the grpc error as its cause. It
// panics on an unknown value of EnvClientActorMissing.
func NewClient(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	introduce := []grpc.UnaryClientInterceptor{
		requireActor(refuseMissingActor()), actor.UnaryClientInterceptor(), requestid.ClientInterceptor(),
	}
	introduceStream := make([]grpc.StreamClientInterceptor, len(introduce))
	for i, interceptor := range introduce {
		introduceStream[i] = openingStream(interceptor)
	}

	all := make([]grpc.DialOption, 0, len(opts)+7)
	all = append(all, ClientIdleTimeoutFromEnv(), DefaultCallTimeoutFromEnv(),
		grpc.WithConnectParams(reconnect), grpc.WithKeepaliveParams(lostPeer),
		grpc.WithChainUnaryInterceptor(introduce...), grpc.WithChainStreamInterceptor(introduceStream...),
		// Our own services are never reached through the outbound proxy (network
		// isolation), and grpc-go obeys HTTPS_PROXY unless told not to.
		grpc.WithNoProxy())
	all = append(all, opts...)

	conn, err := grpc.NewClient(lookUpPerAttempt(target), all...) //nolint:forbidigo // this IS the helper the guard sends everyone to
	if err != nil {
		return nil, commonErrors.New(http.StatusInternalServerError).
			Reason(ReasonDialFailed).
			Message("failed to create gRPC client for " + target).
			Cause(err).
			Build()
	}
	return conn, nil
}
