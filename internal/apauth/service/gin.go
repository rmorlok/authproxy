package service

/*
 This file implements middleware specific to the gin framework on top of what's provided in the middlewares.go file.
*/

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apserde"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// GetAuthFromGinContext returns auth info from a request. This auth info can be authenticated or unauthenticated.
func GetAuthFromGinContext(c *gin.Context) *core.RequestAuth {
	if c == nil {
		return nil
	}

	if c.Request == nil {
		return core.NewUnauthenticatedRequestAuth()
	}

	return core.GetAuthFromContext(c.Request.Context())
}

// applyAuthToGinContext applies the auth info to the request context.
func applyAuthToGinContext(c *gin.Context, ra *core.RequestAuth) {
	if c == nil || c.Request == nil {
		return
	}

	ctx := c.Request.Context()
	ctx = ra.ContextWith(ctx)
	ctx = apserde.WithSecretReplay(ctx, ra.Allows(
		namespace.SkipPermissionChecks,
		apserde.SecretResource,
		apserde.SecretReplayVerb,
		"",
	))
	c.Request = c.Request.WithContext(ctx)
}

// applyValidatorToGinContext applies the validator to the request context.
func applyValidatorToGinContext(c *gin.Context, rpv *ResourcePermissionValidator) {
	if c == nil || c.Request == nil {
		return
	}

	ctx := c.Request.Context()
	ctx = rpv.ContextWith(ctx)

	// List queries save permission-derived filters in their cursors. Bind them
	// here so every resource route, including nested lists, checks the current
	// caller, grants, and path before a storage provider can restore those filters.
	owner := ""
	if actor := rpv.ra.GetActor(); actor != nil {
		owner = actor.GetId().String()
	}
	ctx = pagination.WithCursorScope(ctx, c.Request.URL.Path, owner, rpv.ra.PermissionFingerprint)

	c.Request = c.Request.WithContext(ctx)
}

// MustGetAuthFromGinContext returns an authenticated request info. If the request is not authenticated, this
// method panics.
func MustGetAuthFromGinContext(c *gin.Context) *core.RequestAuth {
	ra := GetAuthFromGinContext(c)
	if ra == nil || !ra.IsAuthenticated() {
		panic("request is not authenticated")
	}
	return ra
}

// MustGetValidatorFromGinContext returns a resource validator. If none is present, it panics.
func MustGetValidatorFromGinContext(c *gin.Context) *ResourcePermissionValidator {
	return MustGetValidatorFromContext(c.Request.Context())
}

// Required middleware requires authentication and validates the actor. There must be an authenticated actor, and
// the actor must pass the validators passed here and defaulted in the service.
func (j *service) Required(validators ...AuthValidator) gin.HandlerFunc {
	return j.requiredWithPostValidation(validators, nil)
}

// RequiredWithAuthRedirect is like Required but, when the request is unauthenticated, issues a 302 redirect to
// the login URL produced by gen rather than returning 401. The original request URL is passed through to gen so
// the browser lands back on this endpoint after authenticating (typically with an authToken query param).
func (j *service) RequiredWithAuthRedirect(gen AuthRedirectUrlGenerator, validators ...AuthValidator) gin.HandlerFunc {
	return j.requiredWithRedirectAndPostValidation(gen, validators, nil)
}

// Required middleware requires authentication and validates the actor. There must be an authenticated actor, and
// the actor must pass the validators passed here and defaulted in the service.
func (j *service) requiredWithPostValidation(validators []AuthValidator, postValidation func(gctx *gin.Context, ra *core.RequestAuth)) gin.HandlerFunc {
	return j.requiredWithRedirectAndPostValidation(nil, validators, postValidation)
}

// requiredWithRedirectAndPostValidation is the shared implementation for Required/RequiredWithAuthRedirect and
// the permission builder. If unauthRedirect is nil the behavior matches Required (401 on unauthenticated). If
// set, unauthenticated requests are redirected to the URL produced by unauthRedirect.GetInitiateSessionUrl with
// the current request URL as the returnTo target.
func (j *service) requiredWithRedirectAndPostValidation(unauthRedirect AuthRedirectUrlGenerator, validators []AuthValidator, postValidation func(gctx *gin.Context, ra *core.RequestAuth)) gin.HandlerFunc {
	return func(c *gin.Context) {
		_next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := GetAuthFromRequest(r)

			if !a.IsAuthenticated() {
				if unauthRedirect != nil {
					returnToUrl := j.service.GetBaseUrl() + r.URL.RequestURI()
					http.Redirect(w, r, unauthRedirect.GetInitiateSessionUrl(returnToUrl), http.StatusFound)
					c.Abort()
					return
				}

				// This check is duplicative of the one in Auth, but it's here for clarity.
				httperr.Unauthorized().
					WriteResponse(r.Context(), nil, w)
				c.Abort()
				return
			}

			combinedValidators := combineAuthValidators(j.defaultAuthValidators, validators)
			valid, reason := validateAllAuthValidators(combinedValidators, c, a)
			if !valid {
				httperr.Forbidden(reason).
					WriteResponse(r.Context(), nil, w)
				c.Abort()
				return
			}

			applyAuthToGinContext(c, a)
			c.Next()

			if postValidation != nil {
				postValidation(c, a)
			}
		})

		if unauthRedirect != nil {
			// Use Trace so unauthenticated requests reach _next where we can redirect. Invalid/expired JWTs
			// still short-circuit with an error from establishAuthFromRequest.
			j.Trace(_next, c.Abort).ServeHTTP(c.Writer, c.Request)
		} else {
			j.Auth(_next, c.Abort).ServeHTTP(c.Writer, c.Request)
		}
	}
}

// Optional middleware allows access for unauthenticated users. If the user is authenticated, it validates the
// actor with the supplied validators and the defaults for the service.
func (j *service) Optional(validators ...AuthValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		_next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := GetAuthFromRequest(r)
			if a.IsAuthenticated() {

				combinedValidators := combineAuthValidators(j.defaultAuthValidators, validators)
				valid, reason := validateAllAuthValidators(combinedValidators, c, a)
				if !valid {
					httperr.Forbidden(reason).
						WriteResponse(r.Context(), nil, w)
					c.Abort()
					return
				}
				applyAuthToGinContext(c, a)
			}

			c.Next()
		})
		j.Trace(_next, c.Abort).ServeHTTP(c.Writer, c.Request)
	}
}

// OptionalXsrfNotRequired middleware allows access for unauthenticated users and requests in session that do not have
// Xsrf. If the user is authenticated, it validates the actor with the supplied validators and the defaults for the
// service.
func (j *service) OptionalXsrfNotRequired(validators ...AuthValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		_next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := GetAuthFromRequest(r)
			if a.IsAuthenticated() {
				combinedValidators := combineAuthValidators(j.defaultAuthValidators, validators)
				valid, reason := validateAllAuthValidators(combinedValidators, c, a)
				if !valid {
					httperr.Forbidden(reason).
						WriteResponse(r.Context(), nil, w)
					c.Abort()
					return
				}
				applyAuthToGinContext(c, a)
			}

			c.Next()
		})
		j.TraceXsrfNotRequired(_next, c.Abort).ServeHTTP(c.Writer, c.Request)
	}
}

func (j *service) EstablishGinSession(c *gin.Context, ra *core.RequestAuth) error {
	return j.EstablishSession(c.Request.Context(), c.Writer, ra)
}

func (j *service) EndGinSession(c *gin.Context, ra *core.RequestAuth) error {
	return j.EndSession(c.Request.Context(), c.Writer, ra)
}
