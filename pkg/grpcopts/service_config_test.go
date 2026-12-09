package grpcopts

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// TestNewClient_FirstCallDoesNotWaitForATXTServiceConfig covers the mechanism
// suspected in dev-setup#731 (a possible cause, not an established one).
// grpc-go's dns resolver looks up a TXT service config (`_grpc_config.<host>`)
// after the address and reports the address only when that lookup returns. The
// local DNS server below answers the A query at once and never answers TXT, as
// an upstream resolver that is slow or unreachable would. Without
// grpc.WithDisableServiceConfig the first call on a fresh channel waits for the
// TXT timeouts and fails at its deadline.
func TestNewClient_FirstCallDoesNotWaitForATXTServiceConfig(t *testing.T) {
	dns, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = dns.Close() })
	go serveAddressOnlyDNS(dns, "svc.test")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	target := fmt.Sprintf("dns://%s/svc.test:%d", dns.LocalAddr(), lis.Addr().(*net.TCPAddr).Port)
	conn, err := NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err, "the first call on a fresh channel waited for a DNS TXT service-config lookup")
}

// serveAddressOnlyDNS answers an A query for host with 127.0.0.1, any other A
// or AAAA query with no records, and never answers a TXT query.
func serveAddressOnlyDNS(pc net.PacketConn, host string) {
	const typeA, typeTXT = 1, 16
	buf := make([]byte, 512)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		name, end, ok := questionName(buf[:n])
		if !ok || end+4 > n {
			continue
		}
		qtype := binary.BigEndian.Uint16(buf[end : end+2])
		if qtype == typeTXT {
			continue
		}
		resp := append([]byte(nil), buf[:end+4]...) // header and question
		resp[2], resp[3] = 0x81, 0x80               // a response, recursion desired and available, NOERROR
		binary.BigEndian.PutUint16(resp[6:8], 0)    // answers
		binary.BigEndian.PutUint16(resp[8:10], 0)   // authority records
		binary.BigEndian.PutUint16(resp[10:12], 0)  // additional records (the query's EDNS0 record is not echoed)
		if qtype == typeA && name == host {
			binary.BigEndian.PutUint16(resp[6:8], 1)
			resp = append(resp,
				0xc0, 0x0c, // the name, as a pointer to the question
				0, typeA, 0, 1, // type A, class IN
				0, 0, 0, 30, // TTL
				0, 4, 127, 0, 0, 1)
		}
		_, _ = pc.WriteTo(resp, addr)
	}
}

// questionName reads the first question's name. end is the offset just past
// the name, where the question's type starts.
func questionName(msg []byte) (name string, end int, ok bool) {
	i := 12
	for i < len(msg) && msg[i] != 0 {
		l := int(msg[i])
		if l > 63 || i+1+l > len(msg) {
			return "", 0, false
		}
		if name != "" {
			name += "."
		}
		name += string(msg[i+1 : i+1+l])
		i += l + 1
	}
	if i >= len(msg) {
		return "", 0, false
	}
	return name, i + 1, true
}

// TestNewClient_CodeSetServiceConfigStillApplies pins what NewClient's
// grpc.WithDisableServiceConfig leaves alone: a service config the caller sets
// with grpc.WithDefaultServiceConfig. grpc-go applies that default when service
// configs are disabled (clientconn.go updateResolverStateAndUnlock, the
// disableServiceConfig arm), and the fleet's retry policies ride on it
// (chat-service's tenant client, machinery-service's media, tenant and user
// clients, notification-service's chat and tenant clients, and more). The
// server fails the first two attempts with UNAVAILABLE. With the retry policy
// the call succeeds on the third attempt; without it the first UNAVAILABLE is
// the answer, so the retry came from the code-set config and nothing else.
func TestNewClient_CodeSetServiceConfigStillApplies(t *testing.T) {
	const failures = 2
	retryOnUnavailable := `{
	  "methodConfig": [{
	    "name": [{"service": "grpc.health.v1.Health", "method": "Check"}],
	    "retryPolicy": {
	      "maxAttempts": 4,
	      "initialBackoff": "0.001s",
	      "maxBackoff": "0.001s",
	      "backoffMultiplier": 1.0,
	      "retryableStatusCodes": ["UNAVAILABLE"]
	    }
	  }]
	}`

	cases := []struct {
		name         string
		opts         []grpc.DialOption
		wantCode     codes.Code
		wantAttempts int32
	}{
		{
			name:         "the retry policy from grpc.WithDefaultServiceConfig retries past the failures",
			opts:         []grpc.DialOption{grpc.WithDefaultServiceConfig(retryOnUnavailable)},
			wantCode:     codes.OK,
			wantAttempts: failures + 1,
		},
		{
			name:         "without it the first UNAVAILABLE is the answer",
			wantCode:     codes.Unavailable,
			wantAttempts: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			health := &failingHealthServer{failures: failures}
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv := grpc.NewServer()
			healthpb.RegisterHealthServer(srv, health)
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			opts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, tc.opts...)
			conn, err := NewClient(lis.Addr().String(), opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
			require.Equal(t, tc.wantCode.String(), status.Code(err).String(), "call error: %v", err)
			require.Equal(t, tc.wantAttempts, health.attempts.Load(), "attempts the server saw")
		})
	}
}

// failingHealthServer answers Check with UNAVAILABLE for its first failures
// attempts and SERVING after that, counting every attempt it sees.
type failingHealthServer struct {
	healthpb.UnimplementedHealthServer
	failures int32
	attempts atomic.Int32
}

func (s *failingHealthServer) Check(context.Context, *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	if s.attempts.Add(1) <= s.failures {
		return nil, status.Error(codes.Unavailable, "not yet")
	}
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}
