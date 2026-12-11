package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/UnlockedLabs/unlocked-contracts/features"
	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/permissions"
	"github.com/sirupsen/logrus"
)

// The router puts each route behind the same checks core ran on it before
// the move, with the same answers: the login session and CSRF token, then the
// route's own access checks, then the admin check, then the route's features.

// route is one HTTP route and who may call it.
type route struct {
	Pattern string
	Handler http.Handler
	// Access is who may call the route. The zero value is anyUser.
	Access accessLevel
	// UserParam names the path parameter that holds the user a route is about,
	// such as "id" in "GET /api/program-users/{id}/programs". Then only admins
	// who can see that user may call the route: admins who see every facility
	// see everyone, institution admins their own facility's users. With
	// anyUser, the user themself may too.
	UserParam string
	// Allow is the route's own access check, such as a class in the caller's
	// facility. It runs after UserParam's, and the caller needs to pass both.
	Allow func(r *http.Request, c *identity.Claims) bool
	// Features turns the route off unless every listed feature is enabled for
	// the caller.
	Features []features.Access
	// Screen and Action are what the caller's groups must allow once the
	// screen's permissions are switched on (identity.Claims.Can). Every route
	// names both.
	Screen permissions.Screen
	Action permissions.Action
	// OrScreen is a second screen whose Action allows the route too, for lists
	// that forms on both screens use. Most routes have none.
	OrScreen permissions.Screen
}

// accessLevel is who may call a route.
type accessLevel int

const (
	// anyUser is any logged-in user.
	anyUser accessLevel = iota
	// admin is any admin: facility, department or system.
	admin
)

// newRouter serves srv's routes, each behind requireLogin and its access and
// feature checks, and records each one's metrics. requireLogin checks the
// session and puts the caller's identity.Claims in the request's context, as
// identity.SessionChecker's Require does.
func (srv *server) newRouter(requireLogin func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range srv.routes() {
		mux.Handle(rt.Pattern, observe(rt.Pattern, requireLogin(srv.guard(rt))))
	}
	return securityHeaders(mux)
}

// guard runs rt's access, feature and permission checks before its handler.
func (srv *server) guard(rt route) http.Handler {
	h := requireFeatures(requirePermission(rt), rt.Features)
	switch rt.Access {
	case anyUser:
	case admin:
		h = requireAdmin(h)
	default:
		// Routes are built once at startup, so an unknown level stops the
		// server instead of leaving a route open.
		panic(fmt.Sprintf("route %q: unknown access level %d", rt.Pattern, rt.Access))
	}
	var checks []func(*http.Request, *identity.Claims) bool
	if rt.UserParam != "" {
		checks = append(checks, srv.userCheck(rt))
	}
	if rt.Allow != nil {
		checks = append(checks, rt.Allow)
	}
	if len(checks) == 0 {
		return h
	}
	return requireAll(h, checks)
}

// userCheck is the check for rt's UserParam, core's check for the user in a
// route's path. A misconfigured route stops startup instead of leaving the
// route open or closed by mistake.
func (srv *server) userCheck(rt route) func(*http.Request, *identity.Claims) bool {
	if !strings.Contains(rt.Pattern, "{"+rt.UserParam+"}") {
		panic(fmt.Sprintf("route %q: no path parameter %q", rt.Pattern, rt.UserParam))
	}
	if rt.Access == admin {
		return srv.inFacility("users", rt.UserParam)
	}
	return srv.userInPath(rt.UserParam)
}

// requireAll passes callers who pass every check. Its answer is core's route
// resolver's: plain text, not JSON.
func requireAll(next http.Handler, checks []func(*http.Request, *identity.Claims) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := claimsFrom(r)
		for _, allowed := range checks {
			if !allowed(r, claims) {
				logrus.WithFields(logrus.Fields{
					"handler":     "authMiddleware",
					"method":      r.Method,
					"path":        r.URL.Path,
					"user_id":     claims.UserID,
					"facility_id": claims.FacilityID,
				}).Warn("route resolver denied access to resource")
				http.Error(w, "User is not allowed to view this resource", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// permissionDenied is what a caller's groups didn't allow, so the app can tell
// them.
type permissionDenied struct {
	Screen permissions.Screen `json:"screen"`
	Action permissions.Action `json:"action"`
}

// requirePermission answers 403 when the caller's groups don't allow rt's
// action on its screen, or on its OrScreen if it has one. A route without a
// known screen and action, or with an unknown OrScreen, stops startup instead
// of going unchecked.
func requirePermission(rt route) http.Handler {
	validActions := []permissions.Action{permissions.View, permissions.Add, permissions.Edit, permissions.Delete}
	if !slices.Contains(permissions.All, rt.Screen) || !slices.Contains(validActions, rt.Action) {
		panic(fmt.Sprintf("route %q: unknown screen %q or action %q", rt.Pattern, rt.Screen, rt.Action))
	}
	if rt.OrScreen != "" && !slices.Contains(permissions.All, rt.OrScreen) {
		panic(fmt.Sprintf("route %q: unknown second screen %q", rt.Pattern, rt.OrScreen))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := claimsFrom(r)
		allowed := claims.Can(rt.Screen, rt.Action) ||
			(rt.OrScreen != "" && claims.Can(rt.OrScreen, rt.Action))
		if !allowed {
			logrus.WithFields(logrus.Fields{
				"handler":     "requirePermission",
				"method":      r.Method,
				"path":        r.URL.Path,
				"screen":      rt.Screen,
				"action":      rt.Action,
				"user_id":     claims.UserID,
				"facility_id": claims.FacilityID,
			}).Warn("permission denied")
			writePermissionDenied(w, permissionDenied{Screen: rt.Screen, Action: rt.Action})
			return
		}
		rt.Handler.ServeHTTP(w, r)
	})
}

func writePermissionDenied(w http.ResponseWriter, denied permissionDenied) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	body := resource[permissionDenied]{Message: "You don't have permission to do this", Data: denied}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		logrus.Error("error writing permission denied response: ", err)
	}
}

func requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !claimsFrom(r).IsAdmin() {
			errorResponse(w, http.StatusUnauthorized, "Unauthorized - not admin")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requireFeatures(next http.Handler, required []features.Access) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := claimsFrom(r)
		if !claims.HasFeature(required...) {
			logrus.WithFields(logrus.Fields{
				"handler":           "checkFeatureAccessMiddleware",
				"method":            r.Method,
				"path":              r.URL.Path,
				"required_features": required,
				"user_id":           claims.UserID,
				"facility_id":       claims.FacilityID,
				"feature_access":    claims.FeatureAccess,
			}).Warn("feature not enabled for user")
			errorResponse(w, http.StatusUnauthorized, "Feature not enabled")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders sets core's security headers. No Programs page is framed.
func securityHeaders(next http.Handler) http.Handler {
	dev := os.Getenv("APP_ENV") == "dev"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !dev {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}
