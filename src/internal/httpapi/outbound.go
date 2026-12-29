package httpapi

import (
	"io"
	"net"
	"net/http"
	"time"
)

const MaxResponseBodyBytes = 2 << 20

// NewOutboundClient builds the shared outbound HTTP client for upstream providers.
// Per-call timeouts are enforced via request contexts rather than Client.Timeout.
func NewOutboundClient(version string) *http.Client {
	if version == "" {
		version = defaultVersion
	}
	base := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}
	return &http.Client{
		Transport: &outboundTransport{
			base:      base,
			userAgent: "wf-proxy/" + version,
		},
	}
}

type outboundTransport struct {
	base      http.RoundTripper
	userAgent string
}

func (t *outboundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header.Get("User-Agent") == "" {
		clone.Header.Set("User-Agent", t.userAgent)
	}
	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	if resp.Body != nil {
		resp.Body = &limitedReadCloser{
			Reader: io.LimitReader(resp.Body, MaxResponseBodyBytes),
			Closer: resp.Body,
		}
	}
	return resp, nil
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}
