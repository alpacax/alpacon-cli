package testutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TrustTestServers replaces the system roots with the certificate every httptest TLS server shares.
// Call it once, from the TestMain of a package that sets //go:debug x509usefallbackroots=1.
func TrustTestServers() {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	x509.SetFallbackRoots(roots)
	if _, err := server.Certificate().Verify(x509.VerifyOptions{}); err != nil {
		fmt.Fprintf(os.Stderr, "test servers are not trusted; does the test package set x509usefallbackroots=1? %s\n", err)
		os.Exit(1)
	}
}

// UntrustedTLS returns a config with a certificate no client trusts, TrustTestServers or not.
// Set it on an unstarted httptest server before StartTLS.
func UntrustedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}
