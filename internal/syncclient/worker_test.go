package syncclient_test

import (
	"testing"

	"github.com/rian/antitimely/internal/syncclient"
)

func TestSyncEndpointRequiresTLSOutsideLoopback(t *testing.T) {
	for _, value := range []string{"http://example.com", "http://localhost:9000", "https://u:p@test.example", "https://test.example/?a=1"} {
		if _, err := syncclient.ValidateEndpoint(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"https://test.example/sync", "http://127.0.0.1:9000/", "http://[::1]:9000"} {
		if _, err := syncclient.ValidateEndpoint(value); err != nil {
			t.Errorf("rejected %q: %v", value, err)
		}
	}
}
