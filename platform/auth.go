package platform

import (
	"crypto/subtle"
	"net/http"
)

// RequireUser answers 401 unless the gateway identified a signed-in user.
func RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := IdentityFrom(r).User(); !ok {
			WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Sign in to continue.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireRole answers 401 for an anonymous caller and 403 for a caller without one of the roles.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := IdentityFrom(r)
			if _, ok := id.User(); !ok {
				WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Sign in to continue.")
				return
			}
			if !id.HasRole(roles...) {
				WriteError(w, http.StatusForbidden, "ACCESS_DENIED", "You do not have permission to access this resource.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// InternalOnly guards /internal/** endpoints: the caller must send the shared INTERNAL_API_TOKEN. An empty token
// configures nothing and refuses every call, so a forgotten variable fails closed (InternalCaller).
func InternalOnly(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !InternalCaller(r.Header.Get(HeaderInternalToken), token) {
				WriteError(w, http.StatusForbidden, "ACCESS_DENIED", "internal endpoint")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// InternalCaller: is the X-Internal-Token a request came with this deployment's? While the token is being changed,
// INTERNAL_API_TOKEN_PREVIOUS is accepted too, so that services restarted with the new one and services that still send
// the old one understand each other (cinecut-deploy/local/rotate-secrets.ps1). No token is configured: nobody is.
func InternalCaller(given, token string) bool {
	if token == "" || given == "" {
		return false
	}
	previous := Getenv("INTERNAL_API_TOKEN_PREVIOUS", "")
	return sameToken(given, token) || previous != "" && sameToken(given, previous)
}

func sameToken(given, want string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1
}
