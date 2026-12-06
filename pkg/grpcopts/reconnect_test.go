package grpcopts

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// The values are the whole point of the option, so pin them: a 2 s ceiling on
// the redial wait, 3 s per connection attempt, and grpc-go's own base delay,
// multiplier and jitter (review-service#21's plan changes nothing else).
func TestReconnectParams(t *testing.T) {
	p := reconnectParams()

	assert.Equal(t, 2*time.Second, p.Backoff.MaxDelay)
	assert.Equal(t, 3*time.Second, p.MinConnectTimeout)
	assert.Equal(t, backoff.DefaultConfig.BaseDelay, p.Backoff.BaseDelay)
	assert.InDelta(t, backoff.DefaultConfig.Multiplier, p.Backoff.Multiplier, 0)
	assert.InDelta(t, backoff.DefaultConfig.Jitter, p.Backoff.Jitter, 0)

	// The base delay must not exceed the ceiling, or the ceiling is the only delay.
	assert.LessOrEqual(t, p.Backoff.BaseDelay, p.Backoff.MaxDelay)
	// DefaultConfig is a package variable: building the params must not change it.
	assert.Equal(t, 120*time.Second, backoff.DefaultConfig.MaxDelay)
	assert.NotNil(t, ReconnectBackoff())
}

// reconnectDowntime is how long the upstream stays down in the bounce test. It
// is long enough for grpc-go's default backoff to grow past
// reconnectFirstCallDeadline (attempts at about 0, 1, 2.6, 5.2, 9.3 and 15.8 s
// after the first failure, so the next one lands seconds after the upstream is
// back), and short enough to keep the test quick. review-service#21 measured
// the same effect with a 45 s outage.
const reconnectDowntime = 10 * time.Second

// reconnectFirstCallDeadline bounds the first call after the upstream is back:
// ReconnectMaxDelay plus its 20 % jitter is 2.4 s, and a local connect takes
// milliseconds, so 4 s leaves room for a loaded CI runner.
const reconnectFirstCallDeadline = 4 * time.Second

// review-service#21: a channel whose upstream was down keeps failing long after
// the upstream is back, because grpc-go's reconnect backoff grows up to 120 s.
// With ReconnectBackoff and WaitForReady the first call after recovery succeeds
// within its deadline.
//
// It proves the fixed-address case only: the client dials an IP literal on
// 127.0.0.1, which grpc-go never re-resolves, so the test says nothing about a
// DNS name that stops resolving or comes back at a new address (see
// ReconnectBackoff's «What it does not cover»).
func TestReconnectBackoff_FirstCallAfterRecoverySucceeds(t *testing.T) {
	t.Parallel()

	elapsed, err := bounceAndCall(t, reconnectDowntime, reconnectFirstCallDeadline, ReconnectBackoff())

	require.NoError(t, err, "first call after the upstream came back (waited %v)", elapsed)
	t.Logf("first call after recovery succeeded in %v", elapsed)
}

// bounceAndCall starts a gRPC health server on 127.0.0.1, connects to it by
// that IP literal (no name resolution) with NewClient plus opts, stops the server for down while the client keeps
// calling it, starts it again on the same address, and returns how long the
// first WaitForReady call after the restart took and its error.
func bounceAndCall(t *testing.T, down, deadline time.Duration, opts ...grpc.DialOption) (time.Duration, error) {
	t.Helper()

	srv, addr := serveHealth(t, "127.0.0.1:0")

	opts = append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, opts...)
	conn, err := NewClient(addr, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)

	require.NoError(t, healthCheck(client, 5*time.Second, true), "the channel must be up before the bounce")

	srv.Stop()
	// Keep calling while the upstream is down, as a service under traffic
	// would: the failed connection attempts grow the channel's backoff.
	for until := time.Now().Add(down); time.Now().Before(until); {
		_ = healthCheck(client, 200*time.Millisecond, false)
		time.Sleep(100 * time.Millisecond)
	}

	serveHealth(t, addr)
	start := time.Now()
	err = healthCheck(client, deadline, true)
	return time.Since(start), err
}

// serveHealth serves the standard gRPC health service on addr and returns the
// server and the address it listens on. The listen is retried briefly, because
// the restart reuses the address the stopped server held.
func serveHealth(t *testing.T, addr string) (*grpc.Server, string) {
	t.Helper()

	var lis net.Listener
	var err error
	for range 20 {
		if lis, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.NoError(t, err, "listen on %s", addr)

	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return srv, lis.Addr().String()
}

func healthCheck(client healthpb.HealthClient, deadline time.Duration, waitForReady bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	_, err := client.Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(waitForReady))
	return err
}
