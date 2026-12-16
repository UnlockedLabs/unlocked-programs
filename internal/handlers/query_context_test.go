package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/stretchr/testify/assert"
)

// The acting user is always the session's user, never the one named in the URL.
func TestGetQueryContextIgnoresUserIDParam(t *testing.T) {
	const caller = 7
	callers := map[string]identity.Claims{
		"resident": {UserID: caller, Role: users.Student, FacilityID: 1},
		"admin":    {UserID: caller, Role: users.SystemAdmin, FacilityID: 1},
	}
	queries := []string{"", "user_id=8", "user_id=8&user_id=9", "user_id=", "user_id=abc", "user_id=-1", "user_id=0", "user_id=%38"}
	for role, claims := range callers {
		for _, q := range queries {
			t.Run(role+"/"+q, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, "/api/student-calendar?"+q, nil)
				r = r.WithContext(identity.NewContext(r.Context(), &claims))
				assert.Equal(t, uint(caller), getQueryContext(r).UserID)
			})
		}
	}
}
