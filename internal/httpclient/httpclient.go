// Package httpclient builds the HTTP clients of the integration
package httpclient

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/HiitCat/gowitness-redamon-integration/internal/config"
)

// New returns a client that trusts the system certificates plus t.CAFile.
// timeout 0 means no overall timeout, for long polls bounded by their context.
func New(t config.TLS, timeout time.Duration) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if t.CAFile != "" {
		pem, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no PEM certificate found", t.CAFile)
		}
		tlsConfig.RootCAs = pool
	}
	tlsConfig.InsecureSkipVerify = t.Insecure

	transport := http.DefaultTransport.(*http.Transport).Clone() // keeps HTTPS_PROXY / NO_PROXY
	transport.TLSClientConfig = tlsConfig
	transport.MaxIdleConnsPerHost = 4
	transport.ResponseHeaderTimeout = 0
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}
