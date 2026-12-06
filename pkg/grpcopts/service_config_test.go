package grpcopts

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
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
