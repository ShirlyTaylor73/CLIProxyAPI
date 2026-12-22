package proxyutil

import (
	"fmt"
	"net/http"
)

// ConfigError reports a proxy setting that is present but unusable. Callers must
// fail the request instead of bypassing the proxy, because a silent direct
// connection exposes the host address the proxy was configured to hide.
type ConfigError struct {
	// Setting is the redacted proxy setting and is safe to log.
	Setting string
	// Cause describes the problem without credentials.
	Cause error
}

func (e *ConfigError) Error() string {
	if e == nil {
		return "invalid proxy configuration"
	}
	return fmt.Sprintf("invalid proxy configuration %q: %v", e.Setting, e.Cause)
}

// Unwrap returns the underlying cause.
func (e *ConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NewConfigError redacts raw and wraps cause.
func NewConfigError(raw string, cause error) *ConfigError {
	return &ConfigError{Setting: Redact(raw), Cause: cause}
}

type errorTransport struct{ err error }

// NewErrorTransport returns a RoundTripper that fails every request with err
// before any connection is opened.
func NewErrorTransport(err error) http.RoundTripper { return errorTransport{err: err} }

func (t errorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, t.err
}
