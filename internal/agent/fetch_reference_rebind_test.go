package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jtarchie/topbanana/internal/netguard"
)

// TestFetchReference_GuardsAtConnect: validateReferenceURL vets the first DNS answer only; the connect must re-check the address it actually dials (DNS rebinding).
func TestFetchReference_GuardsAtConnect(t *testing.T) {
	_, err := validateReferenceURL("http://rebind.example/", func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	})
	if err != nil {
		t.Fatalf("public answer refused: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>internal</body></html>"))
	}))
	defer srv.Close()

	// The second resolution answers loopback; the httptest URL stands in for it.
	_, _, _, err = fetchPage(context.Background(), newFetchReferenceClient(), srv.URL+"/")
	if !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("fetch of a loopback address = %v, want netguard.ErrBlocked", err)
	}
}
