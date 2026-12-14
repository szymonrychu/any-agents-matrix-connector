package kagent

import (
	"net/http"
	"testing"
)

// The owner login goes over this connection: it must not follow HTTP_PROXY or HTTPS_PROXY.
func TestHTTPClientUsesNoProxy(t *testing.T) {
	tr, ok := newHTTPClient().Transport.(limitTransport).next.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("transport = %+v, want an http.Transport without Proxy", tr)
	}
}
