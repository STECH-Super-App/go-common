package kafkaauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
)

// Regression: with no KAFKA_USER (local/plaintext dev), Transport must return a
// usable non-nil RoundTripper (kafka.DefaultTransport), never a typed-nil
// *kafka.Transport. A typed-nil pointer stored in kafka.Writer.Transport (an
// interface) is itself non-nil, so kafka-go skips its DefaultTransport fallback
// and panics with a nil-pointer dereference on the first write.
func TestTransportWithoutCredentialsReturnsDefault(t *testing.T) {
	t.Setenv("KAFKA_USER", "")
	t.Setenv("KAFKA_PASSWORD", "")

	rt := Transport()
	if rt == nil {
		t.Fatal("Transport() returned a nil interface; want kafka.DefaultTransport")
	}
	if rt != kafka.DefaultTransport {
		t.Errorf("want kafka.DefaultTransport, got %#v", rt)
	}

	// Storing it in the Writer's interface field must not leave a typed-nil.
	w := kafka.Writer{Transport: rt}
	if w.Transport == nil {
		t.Fatal("Writer.Transport is nil after assignment; typed-nil leaked")
	}
}

// With credentials set, Transport returns a SASL/SCRAM-SHA-512 + TLS transport.
func TestTransportWithCredentialsReturnsSASLTransport(t *testing.T) {
	t.Setenv("KAFKA_USER", "svc")
	t.Setenv("KAFKA_PASSWORD", "secret")

	tr, ok := Transport().(*kafka.Transport)
	if !ok {
		t.Fatalf("want *kafka.Transport, got %T", Transport())
	}
	if tr.SASL == nil {
		t.Error("SASL mechanism not set on transport")
	}
	if tr.TLS == nil {
		t.Error("TLS config not set on transport")
	}
}

// handshake dials srv with the package's TLS config, the way kafka-go does:
// ServerName is the dialled host.
func handshake(t *testing.T, srv *httptest.Server, host string) error {
	t.Helper()
	cfg := tlsConfig().Clone()
	cfg.ServerName = host
	conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), cfg)
	if err == nil {
		_ = conn.Close()
	}
	return err
}

func serverPEM(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestTLSConfigVerifiesTheBrokerAgainstTheGivenCA(t *testing.T) {
	broker := httptest.NewTLSServer(nil)
	defer broker.Close()

	t.Setenv("KAFKA_CA_CERT", serverPEM(broker))
	if err := handshake(t, broker, "example.com"); err != nil { // httptest's certificate names example.com
		t.Fatalf("a broker signed by the CA was refused: %v", err)
	}
	if err := handshake(t, broker, "another-host.kafka.svc"); err == nil {
		t.Error("a certificate for another host name was accepted")
	}
}

func TestTLSConfigRefusesABrokerOfAnotherCA(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, NotAfter: time.Now().Add(time.Hour)}
	other, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	broker := httptest.NewTLSServer(nil)
	defer broker.Close()

	t.Setenv("KAFKA_CA_CERT", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other})))
	if err := handshake(t, broker, "example.com"); err == nil {
		t.Error("a broker signed by an unknown CA was accepted")
	}
}

func TestTLSConfigWithoutACAKeepsTheUnverifiedMode(t *testing.T) {
	t.Setenv("KAFKA_CA_CERT", "")
	if !tlsConfig().InsecureSkipVerify {
		t.Error("want the previous behaviour when KAFKA_CA_CERT is unset")
	}
}

func TestTLSConfigPanicsOnACAValueWithoutACertificate(t *testing.T) {
	t.Setenv("KAFKA_CA_CERT", "not a certificate")
	defer func() {
		if recover() == nil {
			t.Error("a broken KAFKA_CA_CERT must stop the process, never switch verification off")
		}
	}()
	tlsConfig()
}
