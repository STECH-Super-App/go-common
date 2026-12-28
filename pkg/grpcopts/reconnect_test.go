package grpcopts_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/STECH-Super-App/go-common/pkg/grpcopts"
)

// With grpc-go's own settings the first attempt after 6 seconds of outage comes
// about 3.5 seconds later, and after a long one up to two minutes later.
func TestNewClient_NoticesSoonThatAServiceIsBack(t *testing.T) {
	addr, stop := serveHealth(t, "127.0.0.1:0")
	conn, err := grpcopts.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := healthpb.NewHealthClient(conn)
	require.NoError(t, check(client))

	stop()
	for down := time.Now(); time.Since(down) < 6*time.Second; time.Sleep(200 * time.Millisecond) {
		require.Error(t, check(client))
	}

	_, stop = serveHealth(t, addr)
	defer stop()
	require.Eventually(t, func() bool { return check(client) == nil }, 2500*time.Millisecond, 50*time.Millisecond)
}

func check(client healthpb.HealthClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := client.Check(ctx, &healthpb.HealthCheckRequest{})
	return err
}

func serveHealth(t *testing.T, addr string) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	server := grpc.NewServer()
	healthpb.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().String(), server.Stop
}
