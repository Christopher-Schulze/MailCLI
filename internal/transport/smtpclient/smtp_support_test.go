package smtpclient

import "crypto/tls"

// WithTLSConfig overrides the TLS configuration used for the STARTTLS
// handshake. Test-only hook so self-signed fake servers work; production
// callers keep the default verified configuration.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(c *Client) { c.tlsConfig = cfg }
}
