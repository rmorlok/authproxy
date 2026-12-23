package rawproxy

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// RunExec executes one curl or wget command through an ephemeral connection
// proxy listener. It rewrites the first HTTP(S) URL to the listener, preserving
// the path and query, and forwards the remaining arguments and streams. When
// no upstream base was configured, the URL's scheme and host determine it.
// The caller owns cancellation and process exit handling. A child process
// failure is returned as an exec.ExitError after listener cleanup runs.
func (o Options) RunExec(
	ctx context.Context,
	tool string,
	toolArgs []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	if tool != "curl" && tool != "wget" {
		return fmt.Errorf("ap proxy: unexpected positional %q (only `curl <args>` or `wget <args>` are supported)", tool)
	}
	if _, err := exec.LookPath(tool); err != nil {
		return fmt.Errorf("ap proxy %s: %w", tool, err)
	}

	urlIdx, origURL, err := findURLArg(toolArgs)
	if err != nil {
		return fmt.Errorf("ap proxy %s: %w", tool, err)
	}
	if o.UpstreamBase == nil {
		o.UpstreamBase, _ = url.Parse(origURL.Scheme + "://" + origURL.Host)
	}cmd/ap-agent/config.go

	listenURL, shutdown, err := o.StartListener("127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("ap proxy %s: start listener: %w", tool, err)
	}

	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdown(ctx)
	}()

	listenU, _ := url.Parse(listenURL)
	rewritten := *origURL
	rewritten.Scheme = listenU.Scheme
	rewritten.Host = listenU.Host

	// Replace the URL in a copy of argv without changing its flag form.
	toolArgs = append([]string(nil), toolArgs...)
	if strings.HasPrefix(toolArgs[urlIdx], "--url=") {
		toolArgs[urlIdx] = "--url=" + rewritten.String()
	} else {
		toolArgs[urlIdx] = rewritten.String()
	}

	cmd := exec.CommandContext(ctx, tool, toolArgs...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = o.ChildEnv

	return cmd.Run()
}

// findURLArg locates the first HTTP(S) URL inside the tool's argv and returns
// its index and parsed URL. It recognizes positional URLs and the --url <url>
// and --url=<url> forms.
func findURLArg(args []string) (int, *url.URL, error) {
	for i, a := range args {
		// --url <value> stores the value at i+1.
		if a == "--url" && i+1 < len(args) {
			if u, ok := parseAbsHTTP(args[i+1]); ok {
				return i + 1, u, nil
			}
		}

		// --url=<value> stores the value as the suffix.
		if strings.HasPrefix(a, "--url=") {
			if u, ok := parseAbsHTTP(strings.TrimPrefix(a, "--url=")); ok {
				return i, u, nil
			}
		}

		if !strings.HasPrefix(a, "-") {
			if u, ok := parseAbsHTTP(a); ok {
				return i, u, nil
			}
		}
	}

	return -1, nil, fmt.Errorf("could not find an http(s) URL in the curl args")
}

// parseAbsHTTP recognizes only absolute HTTP and HTTPS URLs as candidates
// for rewriting.
func parseAbsHTTP(s string) (*url.URL, bool) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, false
	}

	if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, false
	}

	return u, true
}
