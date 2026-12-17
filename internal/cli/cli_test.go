package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TOT-Concept/ee-tunnel/internal/config"
)

// isolateConfig points the pairing state at a scratch directory.
func isolateConfig(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("APPDATA", tmp)
}

// The options of pair are read before and after the token.
func TestPairReadsOptionsInAnyOrder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token": "access", "expires_in": 900}`)
	}))
	defer server.Close()

	for _, args := range [][]string{
		{"pair", "token-1", "--server", server.URL, "--label", "laptop"},
		{"pair", "--server", server.URL, "--label", "laptop", "token-1"},
		{"pair", "--server", server.URL, "token-1", "--label", "laptop"},
	} {
		isolateConfig(t)
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code != 0 {
			t.Errorf("%v: exit %d, stderr %q", args, code, stderr.String())
			continue
		}
		cfg, token, err := config.Load()
		if err != nil || token != "token-1" || cfg.ServerURL != server.URL || cfg.Label != "laptop" {
			t.Errorf("%v: cfg %+v, token %q, err %v", args, cfg, token, err)
		}
	}
}

func TestPairRefusesTwoTokensAndAMissingServer(t *testing.T) {
	isolateConfig(t)
	for _, tc := range []struct{ line, want string }{
		{"pair one two --server http://localhost:1", "pair: takes one token at most"},
		{"pair one", "pair: --server is required"},
	} {
		var stdout, stderr bytes.Buffer
		code := Run(strings.Fields(tc.line), &stdout, &stderr)
		if code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%s: exit %d, stderr %q", tc.line, code, stderr.String())
		}
	}
}
