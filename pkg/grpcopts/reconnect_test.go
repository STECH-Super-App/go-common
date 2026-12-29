package grpcopts_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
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

// While the cluster DNS restarts, no name can be looked up. grpc-go's own lookup
// asks again later and later: after 9 seconds the next try is about 5 seconds away.
func TestNewClient_NoticesSoonThatANameIsKnownAgain(t *testing.T) {
	addr, stop := serveHealth(t, "127.0.0.1:0")
	defer stop()
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	var dnsIsUp atomic.Bool
	replaceDNS(t, &dnsIsUp)

	conn, err := grpcopts.NewClient("some-service:"+port, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := healthpb.NewHealthClient(conn)
	for down := time.Now(); time.Since(down) < 9*time.Second; time.Sleep(200 * time.Millisecond) {
		require.Error(t, check(client))
	}

	dnsIsUp.Store(true)
	require.Eventually(t, func() bool { return check(client) == nil }, 3*time.Second, 50*time.Millisecond)
}

// replaceDNS gives the test a DNS server of its own: down until up is set, then
// every name is 127.0.0.1.
func replaceDNS(t *testing.T, up *atomic.Bool) {
	t.Helper()
	original := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = original })
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			if !up.Load() {
				return nil, &net.OpError{Op: "dial", Net: "udp", Err: errors.New("no DNS server")}
			}
			client, server := net.Pipe()
			go answerWithLocalhost(server)
			return client, nil
		},
	}
}

// answerWithLocalhost serves one query. On a stream a DNS message follows its
// length in two bytes.
func answerWithLocalhost(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	raw := make([]byte, binary.BigEndian.Uint16(size[:]))
	if _, err := io.ReadFull(conn, raw); err != nil {
		return
	}
	var query dnsmessage.Message
	if err := query.Unpack(raw); err != nil || len(query.Questions) == 0 {
		return
	}

	asked := query.Questions[0]
	reply := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: query.ID, Response: true, RecursionAvailable: true},
		Questions: []dnsmessage.Question{asked},
	}
	if asked.Type == dnsmessage.TypeA {
		reply.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: asked.Name, Type: asked.Type, Class: asked.Class},
			Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
		}}
	}
	packed, err := reply.Pack()
	if err != nil {
		return
	}
	binary.BigEndian.PutUint16(size[:], uint16(len(packed))) //nolint:gosec // one answer, far below 64 KiB
	_, _ = conn.Write(append(size[:], packed...))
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
