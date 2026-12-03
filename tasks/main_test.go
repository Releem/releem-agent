package tasks

import (
	"errors"
	"net/http"
	"os"
	"testing"
)

// blockedTransport fails every request that a test did not stub, so a test can
// never reach the production Releem API (for example, a panic report sent by
// utils.HandlePanic).
type blockedTransport struct{}

func (blockedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return nil, errors.New("tasks tests must stub HTTP; blocked request to " + request.URL.String())
}

func TestMain(m *testing.M) {
	http.DefaultTransport = blockedTransport{}
	os.Exit(m.Run())
}
