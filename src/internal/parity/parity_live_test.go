//go:build parity

package parity

import (
	"flag"
	"strings"
	"testing"
)

var (
	oldURL = flag.String("old", "https://ivan-b.com", "base URL of legacy watch-cluster")
	newURL = flag.String("new", "", "base URL of wf-proxy (required)")
	newIP  = flag.String("new-ip", "", "optional IP override for -new preserving TLS SNI and cert verification")
)

func TestLiveParity(t *testing.T) {
	if strings.TrimSpace(*newURL) == "" {
		t.Fatal("flag -new is required (e.g. -new https://watch.bdgn.me)")
	}

	oldClient, err := NewClient(*oldURL, "")
	if err != nil {
		t.Fatalf("old client: %v", err)
	}
	newClient, err := NewClient(*newURL, *newIP)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	RunSuite(t, SuiteConfig{
		OldBaseURL: *oldURL,
		NewBaseURL: *newURL,
		OldClient:  oldClient,
		NewClient:  newClient,
	})
}
