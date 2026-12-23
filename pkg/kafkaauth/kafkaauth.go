// Package kafkaauth centralizes Kafka client authentication so every service
// connects the same way to either a local plaintext broker (compose) or a
// cluster broker (SASL/SCRAM-SHA-512 over TLS: Strimzi `roybee`, :9093).
//
// With KAFKA_USER empty (local dev), Transport returns kafka.DefaultTransport
// and Dialer returns kafka.DefaultDialer: plaintext. With KAFKA_USER set, both
// return SASL+TLS configs.
//
// KAFKA_CA_CERT is the PEM text of the CA that signed the broker's certificate
// (the Secret `kafka-cluster-ca`, key `ca.crt`). Set, the broker's certificate
// and host name are verified against that CA and nothing else. Unset, the
// certificate is NOT verified: the wire is encrypted, but a pod that can answer
// on the broker's address could read and change the traffic. Prod sets it.
// A value that holds no certificate stops the process at start; it never falls
// back to the unverified mode.
package kafkaauth

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/scram"
)

func credentials() (string, string) {
	return os.Getenv("KAFKA_USER"), os.Getenv("KAFKA_PASSWORD")
}

// tlsConfig leaves ServerName empty: kafka-go fills it per connection with the
// host it dials (bootstrap or the advertised broker), which the Strimzi
// certificates name.
func tlsConfig() *tls.Config {
	ca := os.Getenv("KAFKA_CA_CERT")
	if ca == "" {
		// G402: no CA given (see the package comment).
		return &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(ca)) {
		panic("kafkaauth: KAFKA_CA_CERT holds no PEM certificate")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// Transport returns a kafka.RoundTripper for SASL/SCRAM-SHA-512 over TLS when
// KAFKA_USER is set, else kafka.DefaultTransport. It must hand back the library
// default (never a nil *kafka.Transport) because kafka.Writer.Transport is an
// interface field: a typed-nil pointer stored in an interface is itself non-nil,
// so kafka-go would skip its DefaultTransport fallback and dereference the nil
// transport on the first write. Assign unconditionally:
//
//	w := &kafka.Writer{Addr: kafka.TCP(brokers...), Transport: kafkaauth.Transport()}
func Transport() kafka.RoundTripper {
	user, pass := credentials()
	if user == "" {
		return kafka.DefaultTransport
	}
	mech, err := scram.Mechanism(scram.SHA512, user, pass)
	if err != nil {
		panic("kafkaauth: invalid SCRAM credentials: " + err.Error())
	}
	return &kafka.Transport{
		SASL: mech,
		TLS:  tlsConfig(),
	}
}

// Dialer returns a *kafka.Dialer for SASL/SCRAM-SHA-512 over TLS when
// KAFKA_USER is set, else kafka.DefaultDialer. Use in ReaderConfig.Dialer.
func Dialer() *kafka.Dialer {
	user, pass := credentials()
	if user == "" {
		return kafka.DefaultDialer
	}
	mech, err := scram.Mechanism(scram.SHA512, user, pass)
	if err != nil {
		panic("kafkaauth: invalid SCRAM credentials: " + err.Error())
	}
	return &kafka.Dialer{
		Timeout:       10 * time.Second,
		DualStack:     true,
		SASLMechanism: mech,
		TLS:           tlsConfig(),
	}
}
