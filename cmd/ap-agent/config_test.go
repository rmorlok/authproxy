package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadAgentClientTokenRotation reads a fresh token for each command and
// checks the actual header sent by the shared transport.
func TestLoadAgentClientTokenRotation(t *testing.T) {
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	tokenPath := filepath.Join(t.TempDir(), "token")
	env := map[string]string{
		"AUTHPROXY_URL":        server.URL,
		"AUTHPROXY_TOKEN_FILE": tokenPath,
		"AUTHPROXY_TOKEN":      "  environment-token\n",
	}
	getenv := func(key string) string { return env[key] }
	request := func(want string) {
		t.Helper()
		client, err := loadClient(getenv)
		require.NoError(t, err)
		_, _, err = client.Request(t.Context(), http.MethodGet, "agent/connections", nil, nil)
		require.NoError(t, err)
		select {
		case header := <-received:
			require.Equal(t, "Bearer "+want, header)
		default:
			t.Fatal("expected an authenticated request")
		}
	}

	// File credentials take precedence. A subsequent command observes the
	// replacement without requiring the caller to change environment variables.
	require.NoError(t, os.WriteFile(tokenPath, []byte(" file-token-one\n"), 0o600))
	request("file-token-one")
	require.NoError(t, os.WriteFile(tokenPath, []byte("file-token-two\r\n"), 0o600))
	request("file-token-two")

	// The environment token is used when no file is configured.
	delete(env, "AUTHPROXY_TOKEN_FILE")
	request("environment-token")
}

// TestLoadAgentClientTokenFileLimit checks the file byte limit before trimming
// and verifies that a configured file never falls back to the environment token.
func TestLoadAgentClientTokenFileLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private-token-path")
	env := map[string]string{
		"AUTHPROXY_URL":        "https://proxy.example.test",
		"AUTHPROXY_TOKEN_FILE": path,
		"AUTHPROXY_TOKEN":      "private-env-token",
	}
	getenv := func(key string) string { return env[key] }

	// A token ending at the exact raw byte limit is valid.
	atLimit := strings.Repeat("x", maxAgentTokenBytes-1) + "\n"
	require.NoError(t, os.WriteFile(path, []byte(atLimit), 0o600))
	client, err := loadClient(getenv)
	require.NoError(t, err)
	require.NotNil(t, client)

	for _, test := range []struct {
		name, content, wantError string
	}{
		{"oversized", atLimit + " ", "64 KiB"},
		{"blank", " \t\r\n", "AUTHPROXY_TOKEN_FILE does not contain a token"},
		{"invalid characters", "private-token\r\nInjected: value", "invalid bearer token character"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Invalid file contents fail even with a valid environment token.
			require.NoError(t, os.WriteFile(path, []byte(test.content), 0o600))
			client, err := loadClient(getenv)
			require.ErrorContains(t, err, test.wantError)
			require.Nil(t, client)
			require.NotContains(t, err.Error(), "private-token")
			require.NotContains(t, err.Error(), "private-env-token")
		})
	}

	// A missing file is an error and the path remains private.
	require.NoError(t, os.Remove(path))
	client, err = loadClient(getenv)
	require.ErrorContains(t, err, "could not read AUTHPROXY_TOKEN_FILE")
	require.NotContains(t, err.Error(), path)
	require.NotContains(t, err.Error(), "private-env-token")
	require.Nil(t, client)
}

// TestLoadAgentClientRejectsInvalidEnvironment verifies local errors never
// contain the submitted URL or credential.
func TestLoadAgentClientRejectsInvalidEnvironment(t *testing.T) {
	for _, test := range []struct {
		name, endpoint, token, wantError string
	}{
		{"missing endpoint", "", "private-token", "AUTHPROXY_URL is required"},
		{"wrong scheme", "ftp://private-endpoint/", "private-token", "AUTHPROXY_URL must be a valid"},
		{"URL credentials", "https://private-endpoint:secret@proxy.example.test", "private-token", "AUTHPROXY_URL must be a valid"},
		{"URL query", "https://proxy.example.test?secret=private-endpoint", "private-token", "AUTHPROXY_URL must be a valid"},
		{"URL fragment", "https://proxy.example.test#private-endpoint", "private-token", "AUTHPROXY_URL must be a valid"},
		{"no token", "https://proxy.example.test", " \n", "set AUTHPROXY_TOKEN"},
		{"embedded whitespace", "https://proxy.example.test", "private-token more", "invalid bearer token character"},
		{"embedded control", "https://proxy.example.test", "private-token\x00", "invalid bearer token character"},
		{"non-ASCII token", "https://proxy.example.test", "private-tokené", "invalid bearer token character"},
		{"oversized token", "https://proxy.example.test", strings.Repeat("x", maxAgentTokenBytes+1), "64 KiB"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Invalid arguments are rejected before constructing a usable client.
			env := map[string]string{"AUTHPROXY_URL": test.endpoint, "AUTHPROXY_TOKEN": test.token}
			client, err := loadClient(func(key string) string { return env[key] })
			require.ErrorContains(t, err, test.wantError)
			require.NotContains(t, err.Error(), "private-endpoint")
			require.NotContains(t, err.Error(), "private-token")
			require.Nil(t, client)
		})
	}
}
