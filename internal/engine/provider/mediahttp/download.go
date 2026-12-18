// Package mediahttp opens provider assets without exposing credentials or private networks.
package mediahttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// NewClient permits access to the configured origin and to public asset hosts.
// Headers are attached only at the configured origin, including on redirects.
func NewClient(baseURL string, headers http.Header) (*http.Client, error) {
	origin, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: downloadTransport{origin: origin, headers: headers}, Timeout: time.Minute}, nil
}

// Open gets an asset stream whose body the caller closes.
func Open(ctx context.Context, client *http.Client, assetURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	failure := llm.ProviderFailure(llm.Event{StatusCode: resp.StatusCode, Message: string(body), NoRetry: true,
		RetryAfter: llm.HTTPRetryAfter(resp.Header.Get("Retry-After"))})
	if len(body) == 0 {
		failure.Message = fmt.Sprintf("Media download failed with HTTP %d", resp.StatusCode)
	}
	return nil, failure
}

// A configured provider can serve its own local assets. Other hosts, including
// redirects, must resolve to a public address before any connection is opened.
type downloadTransport struct {
	origin  *url.URL
	headers http.Header
}

func (transport downloadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.User != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Hostname() == "" {
		return nil, errors.New("media download needs an HTTP or HTTPS URL")
	}
	if req.URL.Scheme == transport.origin.Scheme && strings.EqualFold(req.URL.Host, transport.origin.Host) {
		if len(transport.headers) != 0 {
			req = req.Clone(req.Context())
			for key, values := range transport.headers {
				req.Header[key] = values
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	}
	return publicTransport.RoundTrip(req)
}

var publicTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = dialPublicHost
	return t
}()

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func dialPublicHost(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 15 * time.Second}
	for _, address := range addresses {
		ip := address.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedAddressSpace.Contains(ip) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("could not connect to a public media host")
}
