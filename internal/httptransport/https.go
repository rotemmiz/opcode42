// Package httptransport configures the daemon's outbound HTTP transport.
package httptransport

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
)

// WithSystemTrust clones the default transport and adds an explicit CA bundle
// when SSL_CERT_FILE is set, including on platforms that use a system keychain.
func WithSystemTrust() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	path := os.Getenv("SSL_CERT_FILE")
	if path == "" {
		return transport
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return transport
	}
	pool, _ := x509.SystemCertPool()
	if pool == nil {
		pool = x509.NewCertPool()
	}
	if pool.AppendCertsFromPEM(data) {
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return transport
}
