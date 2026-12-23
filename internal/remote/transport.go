// Package remote is the HTTP client used by the local server to call the
// remote_tool agent through an SSH local port forward.
package remote

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// NewHTTPClient creates an HTTP client tuned for loopback tunnel traffic.
// Proxies are explicitly disabled so environment proxy variables cannot route
// requests for 127.0.0.1:<tunnel port> away from the SSH tunnel.
func NewHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return &http.Client{Transport: transport}
}
