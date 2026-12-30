package grpcopts_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/STECH-Super-App/go-common/pkg/grpcopts"
)

// envProxyClient marks the child process of the proxy test and names the client
// it builds.
const envProxyClient = "GRPCOPTS_PROXY_TEST_CLIENT"

// Go reads the proxy variables once per process, so each client runs in a child
// process started with them. The target must not be localhost, which is never
// proxied; .invalid never resolves, so only a proxy could be dialled for it.
func TestNewClient_IgnoresTheOutboundProxy(t *testing.T) {
	const target = "order-service.invalid:50051"

	if kind := os.Getenv(envProxyClient); kind != "" {
		newClient := grpcopts.NewClient
		if kind == "bare" {
			newClient = grpc.NewClient
		}
		conn, err := newClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		require.Error(t, err)
		require.NoError(t, conn.Close())
		return
	}

	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	var dialled atomic.Int32
	go func() {
		for {
			conn, err := proxy.Accept()
			if err != nil {
				return
			}
			dialled.Add(1)
			_ = conn.Close()
		}
	}()

	run := func(client string) int32 {
		before := dialled.Load()
		cmd := exec.Command(os.Args[0], "-test.run=^TestNewClient_IgnoresTheOutboundProxy$", "-test.count=1") //nolint:gosec // this test binary
		cmd.Env = append(os.Environ(), envProxyClient+"="+client,
			"HTTPS_PROXY=http://"+proxy.Addr().String(), "NO_PROXY=", "no_proxy=")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return dialled.Load() - before
	}

	assert.Positive(t, run("bare"), "control: grpc-go alone goes through HTTPS_PROXY")
	assert.Zero(t, run("house"), "NewClient must not")
}
