package pgwire

import (
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
)

// negotiateTLS performs the SSLRequest dance. With "disable" the connection
// stays plain. Otherwise the server is asked; "prefer" falls back to plain
// when the server declines, while "require" and "verify-full" insist.
func negotiateTLS(raw net.Conn, cfg Config) (net.Conn, error) {
	if cfg.SSLMode == "disable" {
		return raw, nil
	}

	var req [8]byte
	binary.BigEndian.PutUint32(req[:4], 8)
	binary.BigEndian.PutUint32(req[4:], 80877103) // SSLRequest code
	if _, err := raw.Write(req[:]); err != nil {
		return nil, fmt.Errorf("pgwire: ssl request: %w", err)
	}
	var answer [1]byte
	if _, err := io.ReadFull(raw, answer[:]); err != nil {
		return nil, fmt.Errorf("pgwire: ssl response: %w", err)
	}

	switch answer[0] {
	case 'S':
		tcfg, err := buildTLSConfig(cfg)
		if err != nil {
			return nil, err
		}
		tconn := tls.Client(raw, tcfg)
		if err := tconn.Handshake(); err != nil {
			return nil, fmt.Errorf("pgwire: tls handshake: %w", err)
		}
		return tconn, nil
	case 'N':
		if cfg.SSLMode == "prefer" && cfg.ChannelBinding != "require" && cfg.SSLCert == "" {
			return raw, nil
		}
		return nil, fmt.Errorf("pgwire: server refused TLS (sslmode=%s)", cfg.SSLMode)
	default:
		return nil, fmt.Errorf("pgwire: unexpected ssl answer %q", answer[0])
	}
}

// buildTLSConfig translates the sslmode and sslrootcert settings into a
// tls.Config:
//
//   - prefer/require encrypt without verifying the peer, unless a root
//     certificate is given - then they behave like verify-ca, matching what
//     users of the standard connection parameters expect;
//   - verify-ca checks the certificate chain but not the host name;
//   - verify-full checks both.
//
// A root certificate file replaces the system trust store - managed
// databases sign their server certificates with their own authority and
// hand out its PEM.
func buildTLSConfig(cfg Config) (*tls.Config, error) {
	mode := cfg.SSLMode
	var roots *x509.CertPool
	if cfg.SSLRootCert != "" {
		pem, err := os.ReadFile(cfg.SSLRootCert)
		if err != nil {
			return nil, fmt.Errorf("pgwire: sslrootcert: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf(
				"pgwire: sslrootcert: no certificates found in %s", cfg.SSLRootCert)
		}
		if mode == "prefer" || mode == "require" {
			mode = "verify-ca"
		}
	}

	t := &tls.Config{ServerName: cfg.Host, RootCAs: roots}
	if cfg.SSLCert != "" || cfg.SSLKey != "" {
		cert, err := tls.LoadX509KeyPair(cfg.SSLCert, cfg.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("pgwire: client certificate: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	switch mode {
	case "verify-full":
	case "verify-ca":
		// Verify the chain explicitly because this mode excludes hostname checks.
		t.InsecureSkipVerify = true
		t.VerifyPeerCertificate = chainVerifier(roots)
	case "prefer", "require":
		t.InsecureSkipVerify = true
	default:
		return nil, fmt.Errorf("pgwire: unsupported TLS mode %q", mode)
	}
	return t, nil
}

// serverEndPoint implements the certificate binding in RFC 5929, section 4.
func serverEndPoint(cert *x509.Certificate) ([]byte, error) {
	switch cert.SignatureAlgorithm {
	case x509.SHA384WithRSA, x509.SHA384WithRSAPSS, x509.ECDSAWithSHA384:
		hash := sha512.Sum384(cert.Raw)
		return hash[:], nil
	case x509.SHA512WithRSA, x509.SHA512WithRSAPSS, x509.ECDSAWithSHA512:
		hash := sha512.Sum512(cert.Raw)
		return hash[:], nil
	case x509.MD5WithRSA, x509.SHA1WithRSA, x509.ECDSAWithSHA1, x509.DSAWithSHA1,
		x509.SHA256WithRSA, x509.SHA256WithRSAPSS, x509.ECDSAWithSHA256, x509.DSAWithSHA256:
		hash := sha256.Sum256(cert.Raw)
		return hash[:], nil
	}
	return nil, fmt.Errorf("pgwire: no channel binding for %s", cert.SignatureAlgorithm)
}

// chainVerifier checks the presented certificate chain against roots (or
// the system pool when roots is nil), ignoring the host name - the
// verify-ca contract.
func chainVerifier(roots *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("pgwire: server presented no certificate")
		}
		certs := make([]*x509.Certificate, 0, len(rawCerts))
		for _, raw := range rawCerts {
			cert, err := x509.ParseCertificate(raw)
			if err != nil {
				return fmt.Errorf("pgwire: server certificate: %w", err)
			}
			certs = append(certs, cert)
		}
		opts := x509.VerifyOptions{
			Roots:         roots,
			Intermediates: x509.NewCertPool(),
		}
		for _, cert := range certs[1:] {
			opts.Intermediates.AddCert(cert)
		}
		if _, err := certs[0].Verify(opts); err != nil {
			return fmt.Errorf("pgwire: verify-ca: %w", err)
		}
		return nil
	}
}
