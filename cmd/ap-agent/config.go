package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rmorlok/authproxy/internal/apauth/jwt"
	"github.com/rmorlok/authproxy/internal/cli/apiclient"
)

const maxAgentTokenBytes = 64 * 1024

// loadClient creates the client for discovery using the default request timeout.
func loadClient(getenv func(string) string) (*apiclient.Client, error) {
	return loadClientWithTimeout(getenv, apiclient.DefaultRequestTimeout)
}

// loadClientWithTimeout creates a bounded JSON client from the host's API
// endpoint and bearer token.
func loadClientWithTimeout(
	getenv func(string) string,
	timeout time.Duration,
) (*apiclient.Client, error) {
	serviceURL, signer, err := loadAgentCredentials(getenv)
	if err != nil {
		return nil, err
	}

	return apiclient.NewClient(
		serviceURL,
		"API", // serviceName
		timeout,
		signer.SignAuthHeader,
	)
}

// loadAgentCredentials reads the host-supplied API endpoint and bearer token
// for both bounded JSON requests and the streaming proxy.
// A configured file takes precedence and is read on each call so the host can
// rotate it. Errors identify the configuration setting without exposing its value.
func loadAgentCredentials(getenv func(string) string) (string, jwt.Signer, error) {
	serviceURL := strings.TrimSpace(getenv("AUTHPROXY_URL"))
	if serviceURL == "" {
		return "", nil, errors.New("AUTHPROXY_URL is required")
	}

	signer, err := loadAgentSigner(getenv)
	if err != nil {
		return "", nil, err
	}

	if err := apiclient.ValidateServiceURL(
		serviceURL,
		"API", // serviceName
	); err != nil {
		return "", nil, errors.New("AUTHPROXY_URL must be a valid HTTP or HTTPS service URL without credentials, query, or fragment")
	}

	return serviceURL, signer, nil
}

// loadAgentSigner reads the current host-supplied bearer token. The proxy
// calls this for each request so a rotated token file takes effect without
// restarting the listener. A configured file takes precedence over the
// environment token, including when reading the file fails.
func loadAgentSigner(getenv func(string) string) (jwt.Signer, error) {
	tokenSetting := "AUTHPROXY_TOKEN"
	var rawToken string
	if path := getenv("AUTHPROXY_TOKEN_FILE"); path != "" {
		tokenSetting = "AUTHPROXY_TOKEN_FILE"
		var err error
		rawToken, err = readAgentTokenFile(path)
		if err != nil {
			return nil, err
		}
	} else {
		rawToken = getenv(tokenSetting)
	}

	if len(rawToken) > maxAgentTokenBytes {
		return nil, errors.New(tokenSetting + " exceeds the 64 KiB token limit")
	}

	token := strings.TrimSpace(rawToken)
	if token == "" {
		if tokenSetting == "AUTHPROXY_TOKEN_FILE" {
			return nil, errors.New("AUTHPROXY_TOKEN_FILE does not contain a token")
		}
		return nil, errors.New("set AUTHPROXY_TOKEN or AUTHPROXY_TOKEN_FILE")
	}

	// A bearer token must fit in a single header value. The server validates
	// the token format, signature, and expiry.
	for i := 0; i < len(token); i++ {
		if token[i] < '!' || token[i] > '~' {
			return nil, errors.New(tokenSetting + " contains an invalid bearer token character")
		}
	}

	return jwt.NewSigner(token), nil
}

// readAgentTokenFile reads at most one byte beyond the token limit so the caller
// can reject oversized files without reading the remainder. Filesystem errors
// are replaced with a generic diagnostic because paths can be sensitive.
func readAgentTokenFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("could not read AUTHPROXY_TOKEN_FILE")
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxAgentTokenBytes+1))
	if err != nil {
		return "", errors.New("could not read AUTHPROXY_TOKEN_FILE")
	}
	return string(data), nil
}
