package grpcopts

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
)

// ReconnectMaxDelay is the longest a channel built with ReconnectBackoff waits
// between two failed connection attempts (before jitter, which adds up to 20 %).
const ReconnectMaxDelay = 2 * time.Second

// ReconnectMinConnectTimeout is the least time ReconnectBackoff gives one
// connection attempt before it is abandoned and the next one is scheduled.
const ReconnectMinConnectTimeout = 3 * time.Second

// ReconnectBackoff returns a dial option that makes a channel redial its
// upstream at least every ReconnectMaxDelay (2 s, plus up to 20 % jitter) after
// the upstream went away, instead of grpc-go's default of up to 120 s. Each
// connection attempt is given ReconnectMinConnectTimeout (3 s) rather than the
// default 20 s. The base delay (1 s), multiplier (1.6) and jitter (0.2) stay
// grpc-go's own (backoff.DefaultConfig).
//
// It is opt-in: NewClient does not apply it. Pass it on the channels whose
// callers must recover quickly once their upstream is back:
//
//	conn, err := grpcopts.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpcopts.ReconnectBackoff())
//
// # Why
//
// After failed connection attempts a channel waits before it redials: 1 s,
// then ×1.6 per failure, up to 120 s. While it waits, every RPC that does not
// set grpc.WaitForReady fails at once with the cached connection error. So a
// client whose upstream was down for a while keeps failing for up to about two
// minutes after the upstream is back, and the failure looks like an outage
// that already ended (review-service#21: reviews answered 503 after
// order-service was restarted, measured on grpc-go v1.80.0). The upstream need
// not even change address: on k8s a Service with no endpoints still resolves
// to its ClusterIP and refuses connections, and grpc-go backs off on that.
//
// # What it does not cover
//
// The option shortens only the wait between connection attempts to the
// addresses the channel already has. It does not change name resolution,
// which grpc-go runs separately with its own process-wide settings:
//
//   - The dns resolver re-resolves no sooner than 30 s after its last good
//     lookup (dns.MinResolutionInterval), however often the channel asks.
//   - After a failed lookup it retries on its own backoff (1 s, ×1.6, up to
//     120 s), not on this channel's.
//
// So the redial promise below holds only while the target keeps resolving to
// the same address (a k8s Service name, an IP literal). A target whose name
// stops resolving (NXDOMAIN — the channel then drops its addresses and waits
// for the next lookup) or comes back at a new address waits for the resolver,
// up to 120 s, and this option does not shorten that.
//
// # This is only half of the fix
//
// A short backoff only makes the channel redial sooner. A call that is not
// WaitForReady still fails at once while the channel is between attempts, so
// pair this option with grpc.WaitForReady(true) on the calls, inside their own
// deadline: the call then waits for the next attempt instead of returning the
// stale error. With both, the first call after an upstream at the same address
// is back succeeds within about ReconnectMaxDelay plus jitter plus one connect.
//
// The cost is a redial every ~2 s per channel while the upstream stays down,
// which is negligible next to the RPCs those callers would be sending anyway.
func ReconnectBackoff() grpc.DialOption {
	return grpc.WithConnectParams(reconnectParams())
}

func reconnectParams() grpc.ConnectParams {
	cfg := backoff.DefaultConfig
	cfg.MaxDelay = ReconnectMaxDelay
	return grpc.ConnectParams{
		Backoff:           cfg,
		MinConnectTimeout: ReconnectMinConnectTimeout,
	}
}
