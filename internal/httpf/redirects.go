package httpf

import "net/http"

// WithoutRedirects derives a client that stops before issuing a redirect
// request. It shares the non-nil client's transport and cookie jar and retains
// its timeout. The caller owns the redirect response body, as with any response.
func WithoutRedirects(client *http.Client) *http.Client {
	derived := *client
	derived.CheckRedirect = func(request *http.Request, _ []*http.Request) error {
		// net/http may open a replay body before calling CheckRedirect. This
		// request will never reach a transport that can close that body.
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return http.ErrUseLastResponse
	}
	return &derived
}
