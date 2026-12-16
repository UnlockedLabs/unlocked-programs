package handlers

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/features"
	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/permissions"
	"github.com/UnlockedLabs/unlocked-contracts/programs"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/database"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/UnlockedLabs/unlocked-programs/internal/testutil"
	"github.com/stretchr/testify/require"
)

// These tests pin what every Programs route answers: the status and the JSON,
// and who may call it. They came from core's
// tests/integration/programs_routes_test.go with its saved responses in
// testdata/routes unchanged, so passing them shows the routes answer exactly
// as they did in core. The five routes that shared a path with core's have
// their new paths. Core's own routes that read Programs data stay in core's
// tests.
//
// Some routes run SQL that only Postgres understands, so on SQLite they answer
// 500. Those cases still pin the route's access and error shape; make dev
// covers the real answer.
//
// Regenerate the saved responses after an intended change with:
//
//	go test ./internal/handlers -run 'TestRoute' -update

var updateGolden = flag.Bool("update", false, "rewrite the saved responses in testdata/routes")

// The live Canvas and Essential Education providers, and the IDs the Programs
// routes give their programs and classes.
const (
	canvasProviderID  = 10
	essentialEdID     = 11
	canvasProgramID   = models.CanvasProgramIDOffset + canvasProviderID
	canvasCourseID    = 101
	canvasClassID     = models.CanvasClassIDOffset + canvasProviderID*1_000_000 + canvasCourseID
	canvasStudentID   = "9001"
	essentialEdUserID = "8001"
)

// newFakeLMS stands in for Canvas (under /canvas) and Essential Education
// (under /ee). It serves TLS because the live provider code refuses plain
// HTTP. Background cache refreshes may still call it after a test ends, so it
// answers anything it doesn't know with 404 instead of failing the test.
func newFakeLMS(t *testing.T) *httptest.Server {
	t.Helper()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	course := map[string]any{
		"id": canvasCourseID, "name": "Intro to Writing", "course_code": "ENG101",
		"start_at": "2026-01-05T00:00:00Z", "end_at": "2099-12-31T00:00:00Z", "time_zone": "America/Chicago",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /canvas/api/v1/accounts/1/courses", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{course})
	})
	mux.HandleFunc("GET /canvas/api/v1/courses/101", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, course)
	})
	mux.HandleFunc("GET /canvas/api/v1/courses/101/enrollments", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{map[string]any{
			"user": map[string]any{"id": 9001}, "created_at": "2026-01-06T00:00:00Z", "enrollment_state": "active",
		}})
	})
	mux.HandleFunc("GET /canvas/api/v1/courses/101/analytics/student_summaries", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{map[string]any{
			"id": 9001, "page_views": 10, "participations": 0,
			"tardiness_breakdown": map[string]any{"total": 4, "missing": 2, "on_time": 2, "late": 0},
		}})
	})
	mux.HandleFunc("GET /canvas/api/v1/calendar_events", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{map[string]any{
			"id": 7001, "title": "Week 1", "workflow_state": "active",
			"start_at": "2026-02-02T15:00:00Z", "end_at": "2026-02-02T16:00:00Z",
		}})
	})
	mux.HandleFunc("GET /canvas/api/v1/users/{id}/courses", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{course})
	})
	mux.HandleFunc("GET /ee/classes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"at_end": true, "records": []any{map[string]any{
			"id": 201, "name": "GED Math", "open_date": "2026-01-05", "close_date": "2099-12-31", "active": 1,
			"students": []any{map[string]any{"id": 8001}}, "schedule_mon": "9:00am-10:00am",
		}}})
	})
	mux.HandleFunc("GET /ee/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"at_end": true, "records": []any{map[string]any{
			"id": 8001, "first_name": "John", "last_name": "Doe", "username": "ee.jdoe",
		}}})
	})
	mux.HandleFunc("/", http.NotFound)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type programsWorld struct {
	north, south *models.Facility
	// jdoe and mmajor are in the North morning cohort; mmajor completed it.
	// newbie isn't enrolled anywhere. leaver and bulkLeaver get deactivated.
	resident, mmajor, newbie, leaver, bulkLeaver, southResident *models.User
	facAdmin, southAdmin, deptAdmin, instructor                 *models.User
}

// claims are u's, with every feature on, as core's test claims had by
// default.
func (w programsWorld) claims(u *models.User) *identity.Claims {
	return &identity.Claims{UserID: u.ID, Username: u.Username, Role: u.Role, FacilityID: u.FacilityID, TimeZone: "America/Chicago", FeatureAccess: features.All}
}

// seedPrograms adds what core's test database started with: its SuperAdmin
// (user 1) at its Default facility (1). Then the facilities and users core's
// test made, and four programs, their classes and cohorts, rooms, events,
// enrollments, attendance and a completion, plus a Canvas and an Essential
// Education provider that point at the fake LMS.
//
//   - Program 1 "Adult Literacy" is offered at North and South. Its North
//     cohort 1 is Active with weekly Monday sessions in early 2026; South has
//     cohort 3.
//   - Program 2 "Welding" is offered at North only. Cohort 2 is Scheduled for
//     2099.
//   - Program 3 is inactive and archived. Program 4 is offered at South only.
func seedPrograms(t *testing.T, db *database.DB, lms *httptest.Server) programsWorld {
	t.Helper()
	testutil.SeedCore(t, db.DB)

	var w programsWorld
	w.north = &models.Facility{Name: "North", Timezone: "America/Chicago"}
	require.NoError(t, db.Create(w.north).Error)
	w.south = &models.Facility{Name: "South", Timezone: "America/Chicago"}
	require.NoError(t, db.Create(w.south).Error)
	for _, u := range []struct {
		user     **models.User
		username string
		role     users.Role
		facility uint
		docID    string
	}{
		{&w.resident, "jdoe", users.Student, w.north.ID, "1001"},
		{&w.mmajor, "mmajor", users.Student, w.north.ID, "1002"},
		{&w.newbie, "newbie", users.Student, w.north.ID, "1003"},
		{&w.leaver, "leaver", users.Student, w.north.ID, "1004"},
		{&w.bulkLeaver, "bulkleaver", users.Student, w.north.ID, "1005"},
		{&w.southResident, "southres", users.Student, w.south.ID, "2001"},
		{&w.facAdmin, "facadmin", users.FacilityAdmin, w.north.ID, ""},
		{&w.southAdmin, "southadmin", users.FacilityAdmin, w.south.ID, ""},
		{&w.deptAdmin, "deptadmin", users.DepartmentAdmin, w.north.ID, ""},
		{&w.instructor, "instructornorth", users.FacilityAdmin, w.north.ID, ""},
	} {
		*u.user = &models.User{Username: u.username, NameFirst: "Test", NameLast: "User", Role: u.role,
			Email: u.username + "@example.com", DocID: models.NilIfBlank(u.docID), FacilityID: u.facility}
		require.NoError(t, db.Create(*u.user).Error)
	}

	day := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	date := func(s string) time.Time {
		d, err := time.Parse("2006-01-02", s)
		require.NoError(t, err)
		return d
	}
	const providerKey = "test-access-key"
	north, south := w.north.ID, w.south.ID
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE users SET name_first = 'John', name_last = 'Doe' WHERE id = ?`, []any{w.resident.ID}},
		{`UPDATE users SET name_first = 'Mary', name_last = 'Major' WHERE id = ?`, []any{w.mmajor.ID}},
		{`UPDATE users SET name_first = 'Ivy', name_last = 'Instructor' WHERE id = ?`, []any{w.instructor.ID}},
		{`INSERT INTO programs (id, name, description, funding_type, is_active, archived_at, has_program_completion, create_user_id, created_at, updated_at) VALUES
			(1, 'Adult Literacy', 'Reading and writing', 'Federal_Grants', true, NULL, true, ?, ?, ?),
			(2, 'Welding', 'Shop safety and welding', 'State_Grants', true, NULL, false, ?, ?, ?),
			(3, 'Old Program', 'Retired', 'Other', false, ?, false, NULL, ?, ?),
			(4, 'South Only', 'Offered at South', 'Other', true, NULL, false, NULL, ?, ?)`,
			[]any{w.deptAdmin.ID, day, day, w.deptAdmin.ID, day, day, day, day, day, day, day}},
		{`INSERT INTO program_types (program_type, program_id) VALUES ('Educational', 1), ('Vocational', 2), ('Life_Skills', 4)`, nil},
		{`INSERT INTO program_credit_types (credit_type, program_id) VALUES ('Completion', 1), ('Earned-time', 2), ('Participation', 4)`, nil},
		{`INSERT INTO facilities_programs (id, program_id, facility_id, created_at, updated_at) VALUES
			(1, 1, ?, ?, ?), (2, 1, ?, ?, ?), (3, 2, ?, ?, ?), (4, 3, ?, ?, ?), (5, 4, ?, ?, ?)`,
			[]any{north, day, day, south, day, day, north, day, day, north, day, day, south, day, day}},
		{`INSERT INTO rooms (id, facility_id, name, created_at, updated_at) VALUES
			(1, ?, 'Room A', ?, ?), (2, ?, 'Room B', ?, ?), (3, ?, 'South Hall', ?, ?)`,
			[]any{north, day, day, north, day, day, south, day, day}},
		{`INSERT INTO program_classes (id, program_id, facility_id, name, description, credit_hours, created_at, updated_at) VALUES
			(1, 1, ?, 'Reading 101', 'Morning reading', 2, ?, ?),
			(2, 2, ?, 'Welding I', NULL, 3, ?, ?),
			(3, 1, ?, 'Reading South', NULL, 2, ?, ?)`,
			[]any{north, day, day, north, day, day, south, day, day}},
		{`INSERT INTO program_class_credit_types (class_id, credit_type) VALUES (1, 'Completion')`, nil},
		{`INSERT INTO program_class_cohorts (id, class_id, program_id, facility_id, capacity, description, start_dt, end_dt, status, credit_hours, create_user_id, created_at, updated_at) VALUES
			(1, 1, 1, ?, 10, 'Morning cohort', ?, ?, 'Active', 2, ?, ?, ?),
			(2, 2, 2, ?, 5, 'Evening cohort', ?, ?, 'Scheduled', 3, ?, ?, ?),
			(3, 3, 1, ?, 8, 'South cohort', ?, ?, 'Active', 2, NULL, ?, ?)`,
			[]any{
				north, date("2026-01-05"), date("2099-12-31"), w.facAdmin.ID, day, day,
				north, date("2099-01-04"), date("2099-06-30"), w.facAdmin.ID, day, day,
				south, date("2026-01-06"), date("2099-12-31"), day, day,
			}},
		{`INSERT INTO program_class_enrollments (id, cohort_id, class_id, user_id, enrollment_status, enrolled_at, enrollment_ended_at, created_at, updated_at) VALUES
			(1, 1, 1, ?, 'Enrolled', ?, NULL, ?, ?),
			(2, 1, 1, ?, 'Completed', ?, ?, ?, ?),
			(3, 1, 1, ?, 'Enrolled', ?, NULL, ?, ?),
			(4, 1, 1, ?, 'Enrolled', ?, NULL, ?, ?),
			(5, 3, 3, ?, 'Enrolled', ?, NULL, ?, ?)`,
			[]any{
				w.resident.ID, date("2026-01-05"), day, day,
				w.mmajor.ID, date("2026-01-05"), date("2026-03-01"), day, day,
				w.leaver.ID, date("2026-01-05"), day, day,
				w.bulkLeaver.ID, date("2026-01-05"), day, day,
				w.southResident.ID, date("2026-01-06"), day, day,
			}},
		{`INSERT INTO class_completions (user_id, cohort_id, class_id, facility_name, credit_type, admin_email, program_owner, program_name, program_id, class_name, cohort_start_dt, enrolled_on_dt, created_at, updated_at)
			VALUES (?, 1, 1, 'North', 'Completion', 'facadmin@example.com', '', 'Adult Literacy', 1, 'Reading 101', ?, ?, ?, ?)`,
			[]any{w.mmajor.ID, date("2026-01-05"), date("2026-01-05"), day, day}},
		{`INSERT INTO program_class_events (id, cohort_id, duration, recurrence_rule, room_id, instructor_id, is_cancelled, created_at, updated_at) VALUES
			(1, 1, '1h', ?, 1, ?, false, ?, ?),
			(2, 2, '1h', ?, 2, ?, false, ?, ?),
			(3, 3, '1h', ?, 3, ?, false, ?, ?)`,
			[]any{
				"DTSTART;TZID=America/Chicago:20260105T090000\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=8", w.instructor.ID, day, day,
				"DTSTART;TZID=America/Chicago:20990105T090000\nRRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=4", w.instructor.ID, day, day,
				"DTSTART;TZID=America/Chicago:20260106T090000\nRRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=8", w.southAdmin.ID, day, day,
			}},
		{`INSERT INTO program_class_event_overrides (id, event_id, duration, override_rrule, is_cancelled, reason, created_at, updated_at)
			VALUES (1, 1, '1h', ?, true, 'Holiday', ?, ?)`,
			[]any{"DTSTART;TZID=America/Chicago:20260112T090000\nRRULE:FREQ=DAILY;COUNT=1", day, day}},
		{`INSERT INTO program_class_event_attendance (event_id, user_id, date, attendance_status, note, create_user_id, created_at, updated_at) VALUES
			(1, ?, '2026-01-05', 'present', NULL, ?, ?, ?),
			(1, ?, '2026-01-05', 'present', NULL, ?, ?, ?),
			(1, ?, '2026-01-19', 'absent_unexcused', 'Sick', ?, ?, ?)`,
			[]any{w.resident.ID, w.facAdmin.ID, day, day, w.mmajor.ID, w.facAdmin.ID, day, day, w.resident.ID, w.facAdmin.ID, day, day}},
		{`INSERT INTO provider_platforms (id, type, name, account_id, access_key, base_url, state, external_auth_provider_id, created_at, updated_at) VALUES
			(?, 'canvas_cloud', 'Canvas College', '1', ?, ?, 'enabled', '', ?, ?),
			(?, 'essential_ed', 'Essential Ed', 'district', ?, ?, 'enabled', '', ?, ?)`,
			[]any{canvasProviderID, providerKey, lms.URL + "/canvas", day, day, essentialEdID, providerKey, lms.URL + "/ee", day, day}},
		{`INSERT INTO provider_user_mappings (user_id, provider_platform_id, external_user_id, external_username, authentication_provider_status, created_at, updated_at) VALUES
			(?, ?, ?, 'jdoe', 'none', ?, ?), (?, ?, ?, 'ee.jdoe', 'none', ?, ?)`,
			[]any{w.resident.ID, canvasProviderID, canvasStudentID, day, day, w.resident.ID, essentialEdID, essentialEdUserID, day, day}},
	} {
		require.NoError(t, db.Exec(stmt.sql, stmt.args...).Error, stmt.sql)
	}
	return w
}

func TestRoutes(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	core := newCoreClient(t, srv)

	resident, facAdmin, deptAdmin := w.claims(w.resident), w.claims(w.facAdmin), w.claims(w.deptAdmin)
	user := func(format string, u *models.User) string { return fmt.Sprintf(format, u.ID) }
	january := "start_dt=2026-01-01&end_dt=2026-01-31"

	// The cases run in order against one database, so later reads show the
	// earlier writes. sorted marks routes whose row order isn't fixed: their
	// arrays are compared in sorted order.
	tests := []struct {
		name   string
		claims *identity.Claims
		method string
		path   string
		body   any
		status int
		sorted bool
	}{
		// Programs
		{"programs", resident, http.MethodGet, "/api/programs", nil, http.StatusOK, false},
		{"programs_search", facAdmin, http.MethodGet, "/api/programs?search=weld", nil, http.StatusOK, false},
		{"programs_paged", facAdmin, http.MethodGet, "/api/programs?page=2&per_page=2&order_by=name", nil, http.StatusOK, false},
		{"program_filters", resident, http.MethodGet, "/api/programs/filters", nil, http.StatusOK, false},
		{"program_by_id", facAdmin, http.MethodGet, "/api/programs/1", nil, http.StatusOK, false},
		{"program_by_id_bad_id", facAdmin, http.MethodGet, "/api/programs/abc", nil, http.StatusBadRequest, false},
		{"program_by_id_missing", facAdmin, http.MethodGet, "/api/programs/999", nil, http.StatusBadRequest, false},
		{"program_canvas", facAdmin, http.MethodGet, fmt.Sprintf("/api/programs/%d", canvasProgramID), nil, http.StatusOK, false},
		{"programs_detailed_list", facAdmin, http.MethodGet, "/api/programs/detailed-list", nil, http.StatusInternalServerError, false},
		{"programs_stats_facility", facAdmin, http.MethodGet, "/api/programs/stats?days=all", nil, http.StatusOK, false},
		{"programs_stats_all", deptAdmin, http.MethodGet, "/api/programs/stats?days=all", nil, http.StatusOK, false},
		{"program_archive_check", facAdmin, http.MethodGet, "/api/programs/1/archive-check", nil, http.StatusOK, false},
		{"program_delete_check", facAdmin, http.MethodGet, "/api/programs/1/delete-check", nil, http.StatusOK, false},
		{"programs_csv", facAdmin, http.MethodGet, "/api/programs/csv", nil, http.StatusInternalServerError, false},
		{"program_create", facAdmin, http.MethodPost, "/api/programs",
			map[string]any{
				"name": "Life Skills", "description": "Everyday skills", "funding_type": "Other", "is_active": true,
				"facilities": []uint{w.north.ID}, "program_types": []map[string]any{{"program_type": "Life_Skills"}},
				"credit_types": []map[string]any{{"credit_type": "Participation"}},
			}, http.StatusCreated, false},
		{"program_create_bad_body", facAdmin, http.MethodPost, "/api/programs", "not an object", http.StatusBadRequest, false},
		{"program_create_missing_name", facAdmin, http.MethodPost, "/api/programs",
			map[string]any{"description": "d", "funding_type": "Other", "facilities": []uint{w.north.ID}}, http.StatusBadRequest, false},
		{"program_create_duplicate", facAdmin, http.MethodPost, "/api/programs",
			map[string]any{"name": "Welding", "description": "d", "funding_type": "Other", "facilities": []uint{w.north.ID}}, http.StatusInternalServerError, false},
		{"program_update", deptAdmin, http.MethodPatch, "/api/programs/5",
			map[string]any{
				"name": "Life Skills", "description": "Everyday skills for re-entry", "funding_type": "Other", "is_active": true,
				"facilities": []uint{w.north.ID, w.south.ID}, "program_types": []map[string]any{{"program_type": "Re-Entry"}},
				"credit_types": []map[string]any{{"credit_type": "Participation"}},
			}, http.StatusOK, false},
		{"program_update_missing", deptAdmin, http.MethodPatch, "/api/programs/999", map[string]any{"name": "x", "facilities": []uint{w.north.ID}}, http.StatusBadRequest, false},
		{"program_status_archive_blocked", deptAdmin, http.MethodPatch, "/api/programs/1/status", map[string]any{"archived_at": "2026-02-01T00:00:00Z"}, http.StatusOK, false},
		{"program_status_inactive", deptAdmin, http.MethodPatch, "/api/programs/5/status", map[string]any{"is_active": false}, http.StatusOK, false},
		{"program_status_missing", deptAdmin, http.MethodPatch, "/api/programs/999/status", map[string]any{"is_active": false}, http.StatusBadRequest, false},
		{"program_history", facAdmin, http.MethodGet, "/api/programs/5/history", nil, http.StatusOK, false},
		{"program_history_status", facAdmin, http.MethodGet, "/api/programs/5/history?categories=status", nil, http.StatusOK, false},
		{"program_delete_blocked", deptAdmin, http.MethodDelete, "/api/programs/1", nil, http.StatusConflict, false},
		{"program_delete", deptAdmin, http.MethodDelete, "/api/programs/5", nil, http.StatusNoContent, false},
		{"programs_after_changes", facAdmin, http.MethodGet, "/api/programs?per_page=50", nil, http.StatusOK, false},

		// Classes (the tier above cohorts)
		{"classes", facAdmin, http.MethodGet, "/api/classes", nil, http.StatusOK, false},
		{"classes_for_program", facAdmin, http.MethodGet, "/api/classes?program_id=1", nil, http.StatusOK, false},
		{"classes_bad_program", facAdmin, http.MethodGet, "/api/classes?program_id=abc", nil, http.StatusBadRequest, false},
		{"class_by_id", resident, http.MethodGet, "/api/classes/1", nil, http.StatusOK, false},
		{"class_by_id_missing", deptAdmin, http.MethodGet, "/api/classes/999", nil, http.StatusBadRequest, false},
		{"class_create", facAdmin, http.MethodPost, "/api/classes",
			map[string]any{"program_id": 2, "name": "Welding II", "description": "Advanced", "credit_hours": 3, "credit_types": []string{"Earned-time"}},
			http.StatusCreated, false},
		{"class_create_no_program", facAdmin, http.MethodPost, "/api/classes", map[string]any{"name": "Nothing"}, http.StatusBadRequest, false},
		{"class_update", facAdmin, http.MethodPatch, "/api/classes/4", map[string]any{"description": "Advanced welding", "credit_types": []string{}}, http.StatusOK, false},
		{"class_update_cohort_field", facAdmin, http.MethodPatch, "/api/classes/4", map[string]any{"status": "Active"}, http.StatusBadRequest, false},

		// Cohorts
		{"program_classes", facAdmin, http.MethodGet, "/api/program-classes", nil, http.StatusOK, false},
		{"program_classes_all_facilities", deptAdmin, http.MethodGet, "/api/program-classes?facility=all&search=reading", nil, http.StatusOK, false},
		{"program_cohorts", facAdmin, http.MethodGet, "/api/programs/1/classes", nil, http.StatusInternalServerError, false},
		{"program_cohorts_none", facAdmin, http.MethodGet, "/api/programs/4/classes", nil, http.StatusOK, false},
		{"program_cohorts_canvas", facAdmin, http.MethodGet, fmt.Sprintf("/api/programs/%d/classes", canvasProgramID), nil, http.StatusOK, false},
		{"cohort_by_id", resident, http.MethodGet, "/api/program-classes/1", nil, http.StatusOK, false},
		{"cohort_by_id_missing", deptAdmin, http.MethodGet, "/api/program-classes/999", nil, http.StatusBadRequest, false},
		{"cohort_canvas", facAdmin, http.MethodGet, fmt.Sprintf("/api/program-classes/%d", canvasClassID), nil, http.StatusOK, false},
		{"cohort_create", facAdmin, http.MethodPost, "/api/programs/2/classes",
			map[string]any{
				"program_class_id": 2, "description": "Weekend cohort", "status": "Scheduled", "capacity": 4,
				"start_dt": "2099-02-01T00:00:00Z", "end_dt": "2099-03-01T00:00:00Z", "credit_hours": 3, "instructor_id": w.instructor.ID,
				"events": []map[string]any{{"recurrence_rule": "DTSTART;TZID=America/Chicago:20990206T090000\nRRULE:FREQ=WEEKLY;BYDAY=SA;COUNT=3", "duration": "1h", "room_id": 2}},
			}, http.StatusCreated, false},
		{"cohort_create_no_instructor", facAdmin, http.MethodPost, "/api/programs/2/classes",
			map[string]any{"description": "d", "status": "Scheduled", "capacity": 4, "start_dt": "2099-02-01T00:00:00Z"}, http.StatusBadRequest, false},
		{"cohort_create_room_conflict", facAdmin, http.MethodPost, "/api/programs/2/classes",
			map[string]any{
				"description": "Clash", "status": "Scheduled", "capacity": 4, "start_dt": "2099-02-01T00:00:00Z", "instructor_id": w.instructor.ID,
				"events": []map[string]any{{"recurrence_rule": "DTSTART;TZID=America/Chicago:20990206T090000\nRRULE:FREQ=WEEKLY;BYDAY=SA;COUNT=1", "duration": "1h", "room_id": 2}},
			}, http.StatusConflict, false},
		{"cohort_update", facAdmin, http.MethodPatch, "/api/programs/2/classes/4", map[string]any{"description": "Weekend cohort, small", "capacity": 3}, http.StatusOK, false},
		{"cohort_update_terminal", facAdmin, http.MethodPatch, "/api/programs/1/classes/1", map[string]any{"capacity": 1}, http.StatusBadRequest, false},
		{"cohorts_update", facAdmin, http.MethodPatch, fmt.Sprintf("/api/program-classes?id=%d", 4), map[string]any{"status": "Scheduled"}, http.StatusOK, false},
		{"cohort_history", facAdmin, http.MethodGet, "/api/program-classes/4/history", nil, http.StatusOK, false},
		{"cohort_history_schedule", facAdmin, http.MethodGet, "/api/program-classes/1/history?categories=schedule", nil, http.StatusOK, false},
		{"cohort_attendance_flags", facAdmin, http.MethodGet, "/api/program-classes/1/attendance-flags", nil, http.StatusOK, false},
		{"cohort_attendance_rate", facAdmin, http.MethodGet, "/api/program-classes/1/attendance-rate", nil, http.StatusInternalServerError, false},
		{"cohort_attendance_rate_canvas", facAdmin, http.MethodGet, fmt.Sprintf("/api/program-classes/%d/attendance-rate", canvasClassID), nil, http.StatusOK, false},
		{"missing_attendance", facAdmin, http.MethodGet, "/api/program-classes/missing-attendance", nil, http.StatusOK, false},
		{"cohort_outcomes", facAdmin, http.MethodGet, "/api/programs/1/classes/outcomes", nil, http.StatusInternalServerError, false},
		{"instructor_classes", facAdmin, http.MethodGet, user("/api/instructors/%d/classes?start_date=2026-01-01&end_date=2026-01-31", w.instructor), nil, http.StatusOK, false},
		{"instructor_classes_no_dates", facAdmin, http.MethodGet, user("/api/instructors/%d/classes", w.instructor), nil, http.StatusBadRequest, false},
		{"bulk_cancel_nothing", facAdmin, http.MethodPost, "/api/program-classes/bulk-cancel",
			map[string]any{"instructorId": w.instructor.ID, "startDate": "2030-01-01", "endDate": "2030-01-31", "reason": "Instructor on leave"}, http.StatusOK, false},
		{"bulk_cancel_short_reason", facAdmin, http.MethodPost, "/api/program-classes/bulk-cancel",
			map[string]any{"instructorId": w.instructor.ID, "startDate": "2030-01-01", "endDate": "2030-01-31", "reason": "short"}, http.StatusBadRequest, false},
		{"cohort_delete_check", facAdmin, http.MethodGet, "/api/program-classes/4/delete-check", nil, http.StatusOK, false},
		{"cohort_delete_check_blocked", facAdmin, http.MethodGet, "/api/program-classes/1/delete-check", nil, http.StatusOK, false},
		{"cohort_delete_blocked", facAdmin, http.MethodDelete, "/api/program-classes/1", nil, http.StatusConflict, false},
		{"cohort_delete_canvas", facAdmin, http.MethodDelete, fmt.Sprintf("/api/program-classes/%d", canvasClassID), nil, http.StatusBadRequest, false},

		// Events and calendars
		{"cohort_events", facAdmin, http.MethodGet, "/api/program-classes/1/events?month=1&year=2026", nil, http.StatusOK, false},
		{"cohort_events_canvas", facAdmin, http.MethodGet, fmt.Sprintf("/api/program-classes/%d/events", canvasClassID), nil, http.StatusOK, false},
		{"student_calendar", resident, http.MethodGet, "/api/student-calendar?" + january, nil, http.StatusOK, false},
		{"student_calendar_bad_range", resident, http.MethodGet, "/api/student-calendar?start_dt=2026-02-01&end_dt=2026-01-01", nil, http.StatusBadRequest, false},
		{"admin_calendar", facAdmin, http.MethodGet, "/api/admin-calendar?" + january, nil, http.StatusOK, false},
		{"admin_calendar_cohort", facAdmin, http.MethodGet, "/api/admin-calendar?cohort_id=1&" + january, nil, http.StatusOK, false},
		{"admin_calendar_bad_cohort", facAdmin, http.MethodGet, "/api/admin-calendar?cohort_id=abc&" + january, nil, http.StatusBadRequest, false},
		{"todays_schedule", facAdmin, http.MethodGet, "/api/program-classes/todays-schedule", nil, http.StatusOK, false},
		{"canvas_schedule", facAdmin, http.MethodGet, fmt.Sprintf("/api/program-classes/%d/canvas-schedule?start_date=2026-02-01&end_date=2026-02-28", canvasClassID), nil, http.StatusOK, false},
		{"canvas_schedule_not_canvas", facAdmin, http.MethodGet, "/api/program-classes/1/canvas-schedule", nil, http.StatusBadRequest, false},
		{"event_create", facAdmin, http.MethodPost, "/api/program-classes/2/events",
			map[string]any{"duration": "1h", "room_id": 1, "instructor_id": w.instructor.ID,
				"recurrence_rule": "DTSTART;TZID=America/Chicago:20990107T120000\nRRULE:FREQ=WEEKLY;BYDAY=TH;UNTIL=20990228T000000Z"}, http.StatusCreated, false},
		{"event_create_no_rule", facAdmin, http.MethodPost, "/api/program-classes/2/events", map[string]any{"room_id": 1}, http.StatusInternalServerError, false},
		{"event_series_reschedule", facAdmin, http.MethodPut, "/api/program-classes/2/events",
			map[string]any{
				"event_series": map[string]any{"id": 2, "duration": "1h", "room_id": 2, "instructor_id": w.instructor.ID,
					"recurrence_rule": "DTSTART;TZID=America/Chicago:20990302T090000\nRRULE:FREQ=WEEKLY;BYDAY=TU;UNTIL=20990330T000000Z"},
				"closed_event_series": map[string]any{"id": 2, "duration": "1h", "room_id": 2, "instructor_id": w.instructor.ID,
					"recurrence_rule": "DTSTART;TZID=America/Chicago:20990105T090000\nRRULE:FREQ=WEEKLY;BYDAY=TU;UNTIL=20990127T000000Z"},
			}, http.StatusCreated, false},
		{"event_overrides", facAdmin, http.MethodPut, "/api/program-classes/1/events/1",
			[]map[string]any{{"override_rrule": "DTSTART;TZID=America/Chicago:20260202T090000\nRRULE:FREQ=DAILY;COUNT=1", "duration": "1h", "is_cancelled": true, "reason": "Staff training"}},
			http.StatusOK, false},
		{"event_override_patch", facAdmin, http.MethodPatch, "/api/program-classes/1/events/1",
			map[string]any{"date": "2026-02-09", "is_cancelled": true, "reason": "Lockdown"}, http.StatusOK, false},
		{"event_override_patch_no_date", facAdmin, http.MethodPatch, "/api/program-classes/1/events/1", map[string]any{"is_cancelled": true}, http.StatusBadRequest, false},
		{"event_override_uncancel", facAdmin, http.MethodPost, "/api/program-classes/1/events/3/uncancel", nil, http.StatusOK, false},
		{"event_override_delete", facAdmin, http.MethodDelete, "/api/program-classes/1/events/2", nil, http.StatusNoContent, false},
		{"event_uncancel_series", facAdmin, http.MethodPost, "/api/program-classes/1/events/1/uncancel-series", map[string]any{"restore_date": "2026-02-16"}, http.StatusOK, false},
		{"event_uncancel_series_no_date", facAdmin, http.MethodPost, "/api/program-classes/1/events/1/uncancel-series", map[string]any{}, http.StatusBadRequest, false},
		{"cohort_events_after_changes", facAdmin, http.MethodGet, "/api/program-classes/1/events?month=2&year=2026", nil, http.StatusOK, false},

		// Rooms and instructors
		{"rooms", facAdmin, http.MethodGet, "/api/rooms", nil, http.StatusOK, false},
		{"room_create", facAdmin, http.MethodPost, "/api/rooms", map[string]any{"name": "Room C"}, http.StatusCreated, false},
		{"room_create_no_name", facAdmin, http.MethodPost, "/api/rooms", map[string]any{"name": ""}, http.StatusBadRequest, false},
		{"facility_instructors", facAdmin, http.MethodGet, fmt.Sprintf("/api/program-facilities/%d/instructors", w.north.ID), nil, http.StatusOK, false},

		// Enrollments
		{"enrollments", facAdmin, http.MethodGet, "/api/program-classes/1/enrollments", nil, http.StatusOK, false},
		{"enrollments_by_status", facAdmin, http.MethodGet, "/api/program-classes/1/enrollments?status=Enrolled", nil, http.StatusInternalServerError, false},
		{"enrollment_conflicts", facAdmin, http.MethodPost, "/api/program-classes/2/enrollment-conflicts", map[string]any{"user_ids": []uint{w.resident.ID}}, http.StatusOK, false},
		{"enrollment_conflicts_none", facAdmin, http.MethodPost, "/api/program-classes/2/enrollment-conflicts", map[string]any{"user_ids": []uint{}}, http.StatusOK, false},
		{"enroll", facAdmin, http.MethodPost, "/api/program-classes/2/enrollments", map[string]any{"user_ids": []uint{w.resident.ID, w.newbie.ID}, "confirm": true}, http.StatusCreated, false},
		{"enroll_missing_cohort", facAdmin, http.MethodPost, "/api/program-classes/999/enrollments", map[string]any{"user_ids": []uint{w.newbie.ID}, "confirm": true}, http.StatusUnauthorized, false},
		{"enrollments_update", facAdmin, http.MethodPatch, "/api/program-classes/2/enrollments",
			map[string]any{"enrollment_status": "Cancelled", "user_ids": []uint{w.newbie.ID}, "change_reason": "Schedule clash"}, http.StatusOK, false},
		{"enrollments_update_invalid", facAdmin, http.MethodPatch, "/api/program-classes/2/enrollments",
			map[string]any{"enrollment_status": "Completed", "user_ids": []uint{w.resident.ID}}, http.StatusBadRequest, false},
		{"enrollment_date", facAdmin, http.MethodPatch, "/api/program-classes/1/enrollments/1/date", map[string]any{"enrolled_date": "2026-01-06T00:00:00Z"}, http.StatusOK, false},
		{"enrollment_date_bad", facAdmin, http.MethodPatch, "/api/program-classes/1/enrollments/1/date", map[string]any{"enrolled_date": "Jan 6"}, http.StatusBadRequest, false},
		{"enrollments_after_changes", facAdmin, http.MethodGet, "/api/program-classes/2/enrollments?status=all", nil, http.StatusOK, false},
		{"enrollment_attendance", facAdmin, http.MethodGet, "/api/programs/1/classes/1/enrollments/1/attendance", nil, http.StatusOK, false},
		{"program_completions", facAdmin, http.MethodGet, user("/api/program-users/%d/program-completions", w.mmajor), nil, http.StatusOK, false},
		{"program_completions_self", w.claims(w.mmajor), http.MethodGet, user("/api/program-users/%d/program-completions?class_id=1", w.mmajor), nil, http.StatusOK, false},

		// Attendance
		{"event_attendance", facAdmin, http.MethodGet, "/api/program-classes/1/events/1/attendance?date=2026-01-05", nil, http.StatusInternalServerError, false},
		{"event_attendance_cancelled", facAdmin, http.MethodGet, "/api/program-classes/1/events/1/attendance?date=2026-01-12", nil, http.StatusConflict, false},
		{"event_attendance_rate", facAdmin, http.MethodGet, "/api/program-classes/1/events/1/attendance-rate", nil, http.StatusInternalServerError, false},
		{"historical_enrollment", facAdmin, http.MethodGet, "/api/program-classes/1/historical-enrollment-batch?dates=2026-01-05,2026-01-19", nil, http.StatusOK, false},
		{"historical_enrollment_no_dates", facAdmin, http.MethodGet, "/api/program-classes/1/historical-enrollment-batch", nil, http.StatusBadRequest, false},
		{"attendance_add", facAdmin, http.MethodPost, "/api/program-classes/1/events/1/attendance",
			[]map[string]any{
				{"user_id": w.resident.ID, "date": "2026-01-26", "attendance_status": "present"},
				{"user_id": w.mmajor.ID, "date": "2026-01-26", "attendance_status": "partial", "check_in_at": "09:00", "check_out_at": "09:30"},
			}, http.StatusOK, false},
		{"attendance_add_future", facAdmin, http.MethodPost, "/api/program-classes/1/events/1/attendance",
			[]map[string]any{{"user_id": w.resident.ID, "date": "2099-01-05", "attendance_status": "present"}}, http.StatusUnprocessableEntity, false},
		{"attendance_add_cancelled", facAdmin, http.MethodPost, "/api/program-classes/1/events/1/attendance",
			[]map[string]any{{"user_id": w.resident.ID, "date": "2026-01-12", "attendance_status": "present"}}, http.StatusConflict, false},
		{"attendance_delete", facAdmin, http.MethodDelete, user("/api/program-classes/1/events/1/attendance/%d?date=2026-01-26", w.resident), nil, http.StatusNoContent, false},
		{"attendance_delete_not_enrolled", facAdmin, http.MethodDelete, user("/api/program-classes/1/events/1/attendance/%d?date=2026-01-26", w.newbie), nil, http.StatusBadRequest, false},
		{"enrollment_attendance_after_changes", facAdmin, http.MethodGet, "/api/programs/1/classes/1/enrollments/2/attendance", nil, http.StatusOK, false},

		// Reports
		{"report_program_outcomes", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "program_outcomes", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z", "class_status": "All"}, http.StatusOK, false},
		{"report_class_roster", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "class_roster", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z", "cohort_id": 1}, http.StatusOK, false},
		{"report_resident_profile", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "resident_profile", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z", "user_id": w.mmajor.ID}, http.StatusOK, false},
		{"report_bad_type", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "nope", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z"}, http.StatusBadRequest, false},
		{"report_comparison_facility_admin", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "facility_comparison", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z"}, http.StatusForbidden, false},
		{"report_roster_no_cohort", facAdmin, http.MethodPost, "/api/reports/generate",
			map[string]any{"type": "class_roster", "format": "csv", "start_date": "2026-01-01T00:00:00Z", "end_date": "2026-06-30T00:00:00Z"}, http.StatusBadRequest, false},

		// A user's programs and attendance, at their new paths
		{"user_programs", resident, http.MethodGet, user("/api/program-users/%d/programs", w.resident), nil, http.StatusInternalServerError, false},
		{"user_attendance_trend", resident, http.MethodGet, user("/api/program-users/%d/attendance-trend", w.resident), nil, http.StatusInternalServerError, false},
		{"user_attendance_export", facAdmin, http.MethodGet, user("/api/program-users/%d/attendance-export?all=true", w.resident), nil, http.StatusOK, false},
		{"enrollments_after_deactivate", facAdmin, http.MethodGet, "/api/program-classes/1/enrollments?status=all", nil, http.StatusOK, false},

		{"cohort_delete", facAdmin, http.MethodDelete, "/api/program-classes/4", nil, http.StatusNoContent, false},
		{"program_classes_after_deletes", facAdmin, http.MethodGet, "/api/program-classes", nil, http.StatusOK, false},
	}
	// Where core's test deactivated a user and a resident through core's
	// routes, core asks Programs to withdraw their enrollments.
	coreSteps := map[string]func(t *testing.T){
		"enrollments_after_deactivate": func(t *testing.T) {
			deactivate(t, srv.store, core, w.leaver.ID)
			deactivate(t, srv.store, core, w.bulkLeaver.ID)
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if step := coreSteps[tt.name]; step != nil {
				step(t)
			}
			resp := call(t, ts, client, tt.claims, tt.method, tt.path, tt.body)
			require.Equal(t, tt.status, resp.status, resp.body)
			body := strings.ReplaceAll(resp.body, lms.URL, "https://lms.test")
			if tt.sorted {
				body = sortArrays(t, body)
			}
			expectGolden(t, tt.name, body)
		})
	}
}

// TestRouteAccess pins each route's access check and its
// program_management flag, the part of a route most easily lost in a move.
// Each route has a path to a North resource ("own" for the North facility
// admin and residents) and, where the check depends on the resource, the same
// route for a South one ("other").
func TestRouteAccess(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	const (
		// anyUser is any logged-in user.
		anyUser = iota
		// admin is any admin.
		admin
		// atFacility is any user whose facility holds the resource, and
		// department and system admins.
		atFacility
		// adminAtFacility is admins of the resource's facility, and
		// department and system admins.
		adminAtFacility
		// deptAdminForAll is any admin, but only department and system
		// admins may add all=true.
		deptAdminForAll
		// selfOrAdmin is the user in the path, admins of that user's
		// facility, and department and system admins.
		selfOrAdmin
		// residentPrograms is any user, but residents also need the
		// resident_programs feature.
		residentPrograms
		// selfOrAdminResidentPrograms is selfOrAdmin, and residents also need
		// the resident_programs feature.
		selfOrAdminResidentPrograms
		// deptAdminOnly is department and system admins.
		deptAdminOnly
	)
	north, south := w.north.ID, w.south.ID
	user := func(format string, u *models.User) string { return fmt.Sprintf(format, u.ID) }
	// canvasClass is a path under a facility's Canvas class, whose ID carries
	// the facility.
	canvasClass := func(facility uint, suffix string) string {
		return fmt.Sprintf("/api/program-classes/%d%s", encodeFacilityCanvasClassID(facility, canvasProviderID, canvasCourseID), suffix)
	}

	routes := []struct {
		method     string
		own, other string
		access     int
		// gated is whether the route needs program_management.
		gated bool
	}{
		// Programs
		{http.MethodGet, "/api/programs", "", anyUser, true},
		{http.MethodGet, "/api/programs/filters", "", anyUser, true},
		{http.MethodGet, "/api/programs/1", "", anyUser, true},
		{http.MethodGet, "/api/programs/detailed-list", "", admin, true},
		{http.MethodGet, "/api/programs/stats", "", admin, true},
		{http.MethodGet, "/api/programs/1/history", "", admin, true},
		{http.MethodGet, "/api/programs/1/archive-check", "", admin, true},
		{http.MethodGet, "/api/programs/1/delete-check", "", admin, true},
		{http.MethodPost, "/api/programs", "", admin, true},
		{http.MethodDelete, "/api/programs/2", "/api/programs/1", adminAtFacility, true},
		{http.MethodPatch, "/api/programs/2/status", "/api/programs/1/status", adminAtFacility, true},
		{http.MethodPatch, "/api/programs/2", "/api/programs/1", adminAtFacility, true},
		{http.MethodGet, "/api/programs/csv", "/api/programs/csv?all=true", deptAdminForAll, true},
		{http.MethodGet, "/api/programs/1/costs", "", deptAdminOnly, true},
		{http.MethodGet, "/api/programs/1/costs/1", "", deptAdminOnly, true},
		{http.MethodGet, "/api/programs/1/costs/1/metrics", "", deptAdminOnly, true},
		{http.MethodGet, "/api/programs/1/costs/summary", "", deptAdminOnly, true},
		{http.MethodGet, "/api/programs/cost-comparison", "", deptAdminOnly, true},
		{http.MethodPost, "/api/programs/1/costs", "", deptAdminOnly, true},
		{http.MethodPatch, "/api/programs/1/costs/1", "", deptAdminOnly, true},

		// Classes
		{http.MethodGet, "/api/classes", "", anyUser, true},
		{http.MethodGet, "/api/classes/1", "/api/classes/3", atFacility, true},
		{http.MethodPost, "/api/classes", "", admin, true},
		{http.MethodPatch, "/api/classes/1", "/api/classes/3", adminAtFacility, true},

		// Cohorts
		{http.MethodGet, "/api/programs/1/classes", "", anyUser, true},
		{http.MethodGet, "/api/program-classes", "", anyUser, true},
		{http.MethodPost, "/api/programs/2/classes", fmt.Sprintf("/api/programs/4/classes?facility_id=%d", south), adminAtFacility, true},
		{http.MethodGet, user("/api/instructors/%d/classes", w.instructor), user("/api/instructors/%d/classes", w.southAdmin), adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/bulk-cancel", "", admin, true},
		{http.MethodGet, "/api/program-classes/1", "/api/program-classes/3", atFacility, true},
		{http.MethodGet, "/api/programs/2/classes/outcomes", fmt.Sprintf("/api/programs/4/classes/outcomes?facility_id=%d", south), adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/1/attendance-flags", "/api/program-classes/3/attendance-flags", adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/missing-attendance", "", admin, true},
		{http.MethodGet, "/api/program-classes/1/attendance-rate", "/api/program-classes/3/attendance-rate", adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/1/history", "/api/program-classes/3/history", adminAtFacility, true},
		{http.MethodPatch, "/api/program-classes?id=1&id=2", "/api/program-classes?id=1&id=3", adminAtFacility, true},
		{http.MethodPatch, "/api/programs/1/classes/1", "/api/programs/1/classes/3", adminAtFacility, true},
		{http.MethodDelete, "/api/program-classes/1", "/api/program-classes/3", adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/1/delete-check", "/api/program-classes/3/delete-check", adminAtFacility, true},

		// Events and calendars
		{http.MethodGet, "/api/student-calendar", "", residentPrograms, true},
		{http.MethodGet, "/api/program-classes/1/events", "", anyUser, true},
		{http.MethodGet, "/api/program-classes/1/canvas-schedule", "", admin, true},
		{http.MethodGet, "/api/admin-calendar", "", admin, true},
		{http.MethodGet, "/api/program-classes/todays-schedule", "", admin, true},
		{http.MethodPut, "/api/program-classes/1/events/1", "/api/program-classes/3/events/3", adminAtFacility, true},
		{http.MethodPatch, "/api/program-classes/1/events/1", "/api/program-classes/3/events/3", adminAtFacility, true},
		{http.MethodDelete, "/api/program-classes/1/events/1", "/api/program-classes/3/events/1", adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/events/1/uncancel", "/api/program-classes/3/events/1/uncancel", adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/events/1/uncancel-series", "/api/program-classes/3/events/3/uncancel-series", adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/events", "/api/program-classes/3/events", adminAtFacility, true},
		{http.MethodPut, "/api/program-classes/1/events", "/api/program-classes/3/events", adminAtFacility, true},

		// Enrollments
		{http.MethodGet, "/api/program-classes/1/enrollments", "/api/program-classes/3/enrollments", adminAtFacility, true},
		{http.MethodGet, canvasClass(north, "/enrollments"), canvasClass(south, "/enrollments"), adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/enrollment-conflicts", "/api/program-classes/3/enrollment-conflicts", adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/enrollments", "/api/program-classes/3/enrollments", adminAtFacility, true},
		{http.MethodPatch, "/api/program-classes/1/enrollments", "/api/program-classes/3/enrollments", adminAtFacility, true},
		{http.MethodPatch, "/api/program-classes/1/enrollments/1/date", "/api/program-classes/3/enrollments/5/date", adminAtFacility, true},
		{http.MethodGet, "/api/programs/1/classes/1/enrollments/1/attendance", "/api/programs/1/classes/3/enrollments/5/attendance", adminAtFacility, true},
		{http.MethodGet, user("/api/program-users/%d/program-completions", w.resident), user("/api/program-users/%d/program-completions", w.southResident), selfOrAdmin, true},

		// Attendance
		{http.MethodGet, "/api/program-classes/1/events/1/attendance", "/api/program-classes/3/events/3/attendance", adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/1/events/1/attendance-rate", "/api/program-classes/3/events/3/attendance-rate", adminAtFacility, true},
		{http.MethodGet, "/api/program-classes/1/historical-enrollment-batch", "/api/program-classes/3/historical-enrollment-batch", adminAtFacility, true},
		{http.MethodPost, "/api/program-classes/1/events/1/attendance", "/api/program-classes/3/events/3/attendance", adminAtFacility, true},
		{http.MethodDelete, user("/api/program-classes/1/events/1/attendance/%d", w.resident), user("/api/program-classes/3/events/3/attendance/%d", w.southResident), adminAtFacility, true},

		// Reports, rooms and instructors
		{http.MethodPost, "/api/reports/generate", "", admin, true},
		{http.MethodGet, "/api/rooms", "", admin, true},
		{http.MethodPost, "/api/rooms", "", admin, true},
		{http.MethodGet, fmt.Sprintf("/api/program-facilities/%d/instructors", north), fmt.Sprintf("/api/program-facilities/%d/instructors", south), adminAtFacility, true},

		// A user's programs and attendance, which were core's resident
		// routes. None needs program_management.
		{http.MethodGet, user("/api/program-users/%d/programs", w.resident), user("/api/program-users/%d/programs", w.southResident), selfOrAdminResidentPrograms, false},
		{http.MethodGet, user("/api/program-users/%d/attendance-trend", w.resident), user("/api/program-users/%d/attendance-trend", w.southResident), selfOrAdmin, false},
		{http.MethodGet, user("/api/program-users/%d/attendance-export", w.resident), user("/api/program-users/%d/attendance-export", w.southResident), adminAtFacility, false},
	}

	// passes asserts the caller gets past every access check. The body isn't
	// valid JSON, so a route that reads one stops there without side effects.
	passes := func(t *testing.T, method, path string, c *identity.Claims) {
		t.Helper()
		resp := call(t, ts, client, c, method, path, "not an object")
		require.NotEqual(t, http.StatusUnauthorized, resp.status, resp.body)
	}
	notAllowed := func(t *testing.T, method, path string, c *identity.Claims) {
		t.Helper()
		resp := call(t, ts, client, c, method, path, map[string]any{})
		require.Equal(t, http.StatusUnauthorized, resp.status, resp.body)
		require.Equal(t, "User is not allowed to view this resource\n", resp.body)
	}
	notAdmin := func(t *testing.T, method, path string, c *identity.Claims) {
		t.Helper()
		resp := call(t, ts, client, c, method, path, map[string]any{})
		require.Equal(t, http.StatusUnauthorized, resp.status, resp.body)
		require.Equal(t, "Unauthorized - not admin", message(t, resp))
	}
	featureOff := func(t *testing.T, method, path string, c *identity.Claims) {
		t.Helper()
		resp := call(t, ts, client, c, method, path, map[string]any{})
		require.Equal(t, http.StatusUnauthorized, resp.status, resp.body)
		require.Equal(t, "Feature not enabled", message(t, resp))
	}

	resident, southResident := w.claims(w.resident), w.claims(w.southResident)
	facAdmin, deptAdmin := w.claims(w.facAdmin), w.claims(w.deptAdmin)
	noPrograms := func(c *identity.Claims) *identity.Claims { return withFeatures(c, features.ProgramManagement) }
	noResidentPrograms := func(c *identity.Claims) *identity.Claims { return withFeatures(c, features.ResidentPrograms) }
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.own, func(t *testing.T) {
			// The North facility admin passes every access check on own, so a
			// 401 here is the feature check. A route for department admins
			// only checks the department admin instead.
			gate := facAdmin
			if rt.access == deptAdminOnly {
				gate = deptAdmin
			}
			if rt.gated {
				featureOff(t, rt.method, rt.own, noPrograms(gate))
			} else {
				passes(t, rt.method, rt.own, noPrograms(gate))
			}

			switch rt.access {
			case anyUser:
				passes(t, rt.method, rt.own, resident)
			case admin:
				notAdmin(t, rt.method, rt.own, resident)
				passes(t, rt.method, rt.own, facAdmin)
			case atFacility:
				passes(t, rt.method, rt.own, resident)
				notAllowed(t, rt.method, rt.other, resident)
				notAllowed(t, rt.method, rt.other, facAdmin)
				passes(t, rt.method, rt.other, deptAdmin)
			case adminAtFacility:
				notAdmin(t, rt.method, rt.own, resident)
				passes(t, rt.method, rt.own, facAdmin)
				notAllowed(t, rt.method, rt.other, facAdmin)
				passes(t, rt.method, rt.other, deptAdmin)
			case deptAdminForAll:
				notAllowed(t, rt.method, rt.own, resident)
				passes(t, rt.method, rt.own, facAdmin)
				notAllowed(t, rt.method, rt.other, facAdmin)
				passes(t, rt.method, rt.other, deptAdmin)
			case selfOrAdmin, selfOrAdminResidentPrograms:
				passes(t, rt.method, rt.own, resident)
				notAllowed(t, rt.method, rt.other, resident)
				notAllowed(t, rt.method, rt.other, facAdmin)
				passes(t, rt.method, rt.own, facAdmin)
				passes(t, rt.method, rt.other, deptAdmin)
				passes(t, rt.method, rt.other, southResident)
				if rt.access == selfOrAdminResidentPrograms {
					notAllowed(t, rt.method, rt.own, noResidentPrograms(resident))
					passes(t, rt.method, rt.own, noResidentPrograms(facAdmin))
				}
			case deptAdminOnly:
				notAllowed(t, rt.method, rt.own, resident)
				notAllowed(t, rt.method, rt.own, facAdmin)
				passes(t, rt.method, rt.own, deptAdmin)
			case residentPrograms:
				passes(t, rt.method, rt.own, resident)
				notAllowed(t, rt.method, rt.own, noResidentPrograms(resident))
				passes(t, rt.method, rt.own, noResidentPrograms(facAdmin))
			}
		})
	}
}

// TestUpdateClassesFacility checks that the bulk class update changes the
// listed classes only when the caller may change every one of them.
func TestUpdateClassesFacility(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	facAdmin, deptAdmin := w.claims(w.facAdmin), w.claims(w.deptAdmin)

	// The cases share one database. Each starts with every class Active and
	// pauses the listed ones, so a class is Paused only if the case changed it.
	tests := []struct {
		name    string
		claims  *identity.Claims
		query   string
		status  int
		changed []uint
	}{
		{"own_classes", facAdmin, "id=1&id=2", http.StatusOK, []uint{1, 2}},
		{"own_class_twice", facAdmin, "id=1&id=1", http.StatusOK, []uint{1}},
		{"other_facility_class", facAdmin, "id=1&id=3", http.StatusUnauthorized, nil},
		{"missing_class", facAdmin, "id=1&id=999", http.StatusUnauthorized, nil},
		{"non_numeric_id", facAdmin, "id=1&id=abc", http.StatusUnauthorized, nil},
		{"no_ids", facAdmin, "", http.StatusUnauthorized, nil},
		{"statewide_admin_other_facility", deptAdmin, "id=3", http.StatusOK, []uint{3}},
		{"statewide_admin_non_numeric_id", deptAdmin, "id=3&id=abc", http.StatusUnauthorized, nil},
		{"statewide_admin_out_of_range_id", deptAdmin, "id=3&id=18446744073709551615", http.StatusUnauthorized, nil},
		{"statewide_admin_zero_id", deptAdmin, "id=3&id=0", http.StatusUnauthorized, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, srv.store.Exec("UPDATE program_class_cohorts SET status = 'Active' WHERE id IN (1, 2, 3)").Error)
			resp := call(t, ts, client, tt.claims, http.MethodPatch, "/api/program-classes?"+tt.query,
				map[string]any{"status": "Paused"})
			require.Equal(t, tt.status, resp.status, resp.body)
			for _, id := range []uint{1, 2, 3} {
				var status string
				require.NoError(t, srv.store.Table("program_class_cohorts").Select("status").Where("id = ?", id).Scan(&status).Error)
				require.Equal(t, slices.Contains(tt.changed, id), status == string(models.Paused), "class %d status %s", id, status)
			}
		})
	}
}

// TestUpdateClassesBody checks that the bulk class update saves the status
// only, and refuses a class that is completed, cancelled, archived or missing.
func TestUpdateClassesBody(t *testing.T) {
	// The fields the bulk update must not change, plus status.
	type classFields struct {
		Status                         models.ClassStatus
		FacilityID, ProgramID, ClassID uint
		Capacity                       int64
		Description                    string
		Archived, Deleted              bool
	}
	read := func(t *testing.T, srv *server) map[uint]classFields {
		var cohorts []models.ProgramClassCohort
		require.NoError(t, srv.store.Unscoped().Where("id IN ?", []uint{1, 2, 3}).Find(&cohorts).Error)
		fields := make(map[uint]classFields, len(cohorts))
		for _, c := range cohorts {
			fields[c.ID] = classFields{c.Status, c.FacilityID, c.ProgramID, c.ClassID, c.Capacity, c.Description, c.ArchivedAt != nil, c.DeletedAt.Valid}
		}
		return fields
	}
	otherFieldLogs := func(t *testing.T, srv *server) int64 {
		var count int64
		require.NoError(t, srv.store.Table("change_log_entries").Where("field_name <> ?", "status").Count(&count).Error)
		return count
	}
	paused := map[string]any{"status": "Paused"}

	tests := []struct {
		name      string
		setup     string
		statewide bool
		query     string
		body      func(w programsWorld) map[string]any
		status    int
		paused    []uint
	}{
		{"status_saved_other_fields_ignored", "", false, "id=2", func(w programsWorld) map[string]any {
			return map[string]any{"status": "Paused", "facility_id": w.south.ID, "program_id": 1, "class_id": 3, "capacity": 99,
				"description": "Moved", "archived_at": "2026-01-01T00:00:00Z", "deleted_at": "2026-01-01T00:00:00Z"}
		}, http.StatusOK, []uint{2}},
		{"statewide_admin_status_saved_other_fields_ignored", "", true, "id=3", func(w programsWorld) map[string]any {
			return map[string]any{"status": "Paused", "facility_id": w.north.ID}
		}, http.StatusOK, []uint{3}},
		{"no_status", "", false, "id=2", func(w programsWorld) map[string]any {
			return map[string]any{"facility_id": w.south.ID}
		}, http.StatusBadRequest, nil},
		{"capacity_only", "", false, "id=2", func(programsWorld) map[string]any {
			return map[string]any{"capacity": 99}
		}, http.StatusBadRequest, nil},
		{"unknown_status", "", false, "id=2", func(programsWorld) map[string]any {
			return map[string]any{"status": "Archived"}
		}, http.StatusBadRequest, nil},
		{"cancelled_class", "UPDATE program_class_cohorts SET status = 'Cancelled' WHERE id = 1", false, "id=1",
			func(programsWorld) map[string]any { return map[string]any{"status": "Active"} }, http.StatusBadRequest, nil},
		{"completed_class", "UPDATE program_class_cohorts SET status = 'Completed' WHERE id = 1", false, "id=1",
			func(programsWorld) map[string]any { return paused }, http.StatusBadRequest, nil},
		{"archived_class", "UPDATE program_class_cohorts SET archived_at = CURRENT_TIMESTAMP WHERE id = 2", false, "id=2",
			func(programsWorld) map[string]any { return paused }, http.StatusBadRequest, nil},
		{"closed_class_in_list", "UPDATE program_class_cohorts SET status = 'Cancelled' WHERE id = 1", false, "id=1&id=2",
			func(programsWorld) map[string]any { return paused }, http.StatusBadRequest, nil},
		{"statewide_admin_missing_class", "", true, "id=3&id=999",
			func(programsWorld) map[string]any { return paused }, http.StatusBadRequest, nil},
		{"statewide_admin_deleted_class", "UPDATE program_class_cohorts SET deleted_at = CURRENT_TIMESTAMP WHERE id = 3", true, "id=3",
			func(programsWorld) map[string]any { return paused }, http.StatusBadRequest, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, client, srv, lms := newRouteTest(t)
			w := seedPrograms(t, srv.store, lms)
			claims := w.claims(w.facAdmin)
			if tt.statewide {
				claims = w.claims(w.deptAdmin)
			}
			if tt.setup != "" {
				require.NoError(t, srv.store.Exec(tt.setup).Error)
			}
			want, wantLogs := read(t, srv), otherFieldLogs(t, srv)

			resp := call(t, ts, client, claims, http.MethodPatch, "/api/program-classes?"+tt.query, tt.body(w))
			require.Equal(t, tt.status, resp.status, resp.body)

			for _, id := range tt.paused {
				f := want[id]
				f.Status = models.Paused
				want[id] = f
			}
			require.Equal(t, want, read(t, srv))
			require.Equal(t, wantLogs, otherFieldLogs(t, srv), "the change log has new entries for fields other than status")
		})
	}
}

// bulkCancelTest is a route test on seedPrograms' world, ready for bulk
// cancels. In it, class 1 meets Mondays at 9 from January 5 to February 23,
// taught by w.instructor, with January 12 already cancelled.
type bulkCancelTest struct {
	ts      *httptest.Server
	client  *http.Client
	srv     *server
	w       programsWorld
	chicago *time.Location
}

// newBulkCancelTest also adds the unique index bulk cancel's insert names in
// its ON CONFLICT, which Postgres has from core's migrations but the test
// schema lacks.
func newBulkCancelTest(t *testing.T) *bulkCancelTest {
	t.Helper()
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	require.NoError(t, srv.store.Exec(`CREATE UNIQUE INDEX unique_event_id_rrule_idx
		ON program_class_event_overrides (event_id, override_rrule) WHERE deleted_at IS NULL`).Error)
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	return &bulkCancelTest{ts: ts, client: client, srv: srv, w: w, chicago: chicago}
}

// addEvent adds a schedule to class 1.
func (bt *bulkCancelTest) addEvent(t *testing.T, id, instructorID uint, rule string) {
	t.Helper()
	now := time.Now()
	require.NoError(t, bt.srv.store.Exec(`INSERT INTO program_class_events (id, cohort_id, duration, recurrence_rule, room_id, instructor_id, is_cancelled, created_at, updated_at)
		VALUES (?, 1, '1h', ?, 2, ?, false, ?, ?)`, id, rule, instructorID, now, now).Error)
}

// changeSession changes one of class 1's sessions the way the Sessions tab
// does.
func (bt *bulkCancelTest) changeSession(t *testing.T, eventID uint, change map[string]any) {
	t.Helper()
	resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodPatch,
		fmt.Sprintf("/api/program-classes/1/events/%d", eventID), change)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
}

// previewDates is the session dates the bulk cancel preview lists for
// w.instructor on date.
func (bt *bulkCancelTest) previewDates(t *testing.T, date string) []string {
	t.Helper()
	resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodGet,
		fmt.Sprintf("/api/instructors/%d/classes?start_date=%s&end_date=%s", bt.w.instructor.ID, date, date), nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	var preview struct {
		Data []models.InstructorClassData `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &preview), resp.body)
	var dates []string
	for _, class := range preview.Data {
		dates = append(dates, class.SessionDates...)
	}
	return dates
}

// bulkCancel cancels w.instructor's sessions from startDate to endDate, as the
// North facility admin.
func (bt *bulkCancelTest) bulkCancel(t *testing.T, startDate, endDate string) models.BulkCancelSessionsResponse {
	t.Helper()
	resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodPost, "/api/program-classes/bulk-cancel",
		map[string]any{"instructorId": bt.w.instructor.ID, "startDate": startDate, "endDate": endDate, "reason": "Instructor unavailable"})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	var body struct {
		Data models.BulkCancelSessionsResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	return body.Data
}

// calendar is class 1's sessions on date as the admin calendar shows them,
// each as "15:04 instructor|facadmin|none live|cancelled".
func (bt *bulkCancelTest) calendar(t *testing.T, date string) []string {
	t.Helper()
	resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodGet,
		"/api/admin-calendar?cohort_id=1&start_dt=2026-01-01&end_dt=2026-03-01", nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	var body struct {
		Data []struct {
			Start        time.Time `json:"start"`
			InstructorID *uint     `json:"instructor_id"`
			IsCancelled  bool      `json:"is_cancelled"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	names := map[uint]string{bt.w.instructor.ID: "instructor", bt.w.facAdmin.ID: "facadmin"}
	var sessions []string
	for _, session := range body.Data {
		start := session.Start.In(bt.chicago)
		if start.Format("2006-01-02") != date {
			continue
		}
		who := "none"
		if session.InstructorID != nil {
			who = names[*session.InstructorID]
		}
		state := "live"
		if session.IsCancelled {
			state = "cancelled"
		}
		sessions = append(sessions, fmt.Sprintf("%s %s %s", start.Format("15:04"), who, state))
	}
	slices.Sort(sessions)
	return sessions
}

// TestBulkCancelSessionsHistory checks that a bulk cancel logs each session it
// cancels the way the Sessions tab does, dated in the caller's time zone, and
// logs no change to the class's status.
func TestBulkCancelSessionsHistory(t *testing.T) {
	bt := newBulkCancelTest(t)
	// A Wednesday evening session, which in UTC falls on Thursday.
	bt.addEvent(t, 4, bt.w.instructor.ID, "DTSTART;TZID=America/Chicago:20260107T190000\nRRULE:FREQ=WEEKLY;BYDAY=WE;COUNT=8")

	// The cases share one database, so each reads only the entries it added.
	tests := []struct {
		name      string
		date      string
		wantRrule string
	}{
		{"morning_session", "2026-01-19", "DTSTART;TZID=America/Chicago:20260119T090000\nRRULE:FREQ=DAILY;COUNT=1"},
		{"evening_session", "2026-01-21", "DTSTART;TZID=America/Chicago:20260121T190000\nRRULE:FREQ=DAILY;COUNT=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lastID uint
			require.NoError(t, bt.srv.store.Model(&models.ChangeLogEntry{}).Select("COALESCE(MAX(id), 0)").Scan(&lastID).Error)

			bt.bulkCancel(t, tt.date, tt.date)

			var logged []models.ChangeLogEntry
			require.NoError(t, bt.srv.store.Where("id > ?", lastID).Find(&logged).Error)
			require.Len(t, logged, 1, "change log entries")
			require.Equal(t, models.TableNameCohort, logged[0].NameTable)
			require.EqualValues(t, 1, logged[0].ParentRefID)
			require.Equal(t, "event_cancelled", logged[0].FieldName)
			require.Equal(t, models.StringPtr(""), logged[0].OldValue)
			require.Equal(t, &tt.wantRrule, logged[0].NewValue)
			require.Equal(t, bt.w.facAdmin.ID, logged[0].UserID)
		})
	}
}

// TestBulkCancelSessionsDays checks that the bulk cancel preview and the bulk
// cancel take the range as the caller's local days, and find the sessions the
// calendar shows on them, evening ones included.
func TestBulkCancelSessionsDays(t *testing.T) {
	bt := newBulkCancelTest(t)
	instructor := bt.w.instructor.ID
	// A Wednesday evening session, which in UTC falls on Thursday.
	bt.addEvent(t, 4, instructor, "DTSTART;TZID=America/Chicago:20260107T190000\nRRULE:FREQ=WEEKLY;BYDAY=WE;COUNT=8")
	// A Friday evening session as Reschedule series saves it: TZID=Local,
	// meaning the caller's time zone, not the server's.
	bt.addEvent(t, 5, instructor, "DTSTART;TZID=Local:20260109T190000\nRRULE:FREQ=WEEKLY;BYDAY=FR;COUNT=8")
	// A Tuesday evening session saved in UTC, as older schedules are.
	bt.addEvent(t, 6, instructor, "DTSTART:20260114T010000Z\nRRULE:FREQ=WEEKLY;BYDAY=WE;COUNT=8")
	// Saturday mornings until January 31, which the calendar shows as the
	// last session.
	bt.addEvent(t, 7, instructor, "DTSTART;TZID=America/Chicago:20260110T090000\nRRULE:FREQ=WEEKLY;BYDAY=SA;UNTIL=20260131T000000Z")

	// The cases share one database, so each picks a different day.
	tests := []struct {
		name string
		date string
		// want is the sessions cancelled, as local start times.
		want []string
	}{
		{"morning_session", "2026-01-19", []string{"09:00"}},
		{"evening_session", "2026-01-21", []string{"19:00"}},
		{"day_after_evening_session", "2026-01-22", nil},
		{"evening_session_saved_in_local_time", "2026-01-23", []string{"19:00"}},
		{"evening_session_saved_in_utc", "2026-01-27", []string{"19:00"}},
		{"session_on_until_date", "2026-01-31", []string{"09:00"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wantDates, wantCancelled []string
			for _, start := range tt.want {
				wantDates = append(wantDates, tt.date)
				wantCancelled = append(wantCancelled, start+" instructor cancelled")
			}
			require.Equal(t, wantDates, bt.previewDates(t, tt.date), "preview")

			bt.bulkCancel(t, tt.date, tt.date)

			require.Equal(t, wantCancelled, bt.calendar(t, tt.date), "calendar")
			require.Empty(t, bt.previewDates(t, tt.date), "preview after the cancel")
		})
	}
}

// TestBulkCancelSessionsCalendarSessions checks that the bulk cancel preview
// and the bulk cancel take the sessions the calendar shows the instructor
// teaching: with a room change, covering for someone, or moved into the
// range, but not covered by a substitute, on someone else's schedule, or in a
// class the Sessions tab can't change.
func TestBulkCancelSessionsCalendarSessions(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, bt *bulkCancelTest)
		date  string
		// wantPreview is the dates the preview lists, and wantCalendar the
		// sessions the calendar shows after the bulk cancel.
		wantPreview  []string
		wantCalendar []string
	}{
		{
			name: "room_change",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-19", "room_id": 2})
			},
			date:         "2026-01-19",
			wantPreview:  []string{"2026-01-19"},
			wantCalendar: []string{"09:00 instructor cancelled"},
		},
		{
			// The calendar lists a changed session whatever the range.
			name: "room_change_on_another_day",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-26", "room_id": 2})
			},
			date:         "2026-01-19",
			wantPreview:  []string{"2026-01-19"},
			wantCalendar: []string{"09:00 instructor cancelled"},
		},
		{
			name: "covered_by_a_substitute",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-19", "instructor_id": bt.w.facAdmin.ID})
			},
			date:         "2026-01-19",
			wantPreview:  nil,
			wantCalendar: []string{"09:00 facadmin live"},
		},
		{
			// In a class that isn't otherwise the instructor's.
			name: "covering_for_someone",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				require.NoError(t, bt.srv.store.Exec(`UPDATE program_class_events SET instructor_id = ? WHERE id = 1`, bt.w.facAdmin.ID).Error)
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-19", "instructor_id": bt.w.instructor.ID})
			},
			date:        "2026-01-19",
			wantPreview: []string{"2026-01-19"},
			// A cancelled session shows its schedule's instructor.
			wantCalendar: []string{"09:00 facadmin cancelled"},
		},
		{
			name: "moved_into_the_range",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-19", "new_date": "2026-01-21", "new_start_time": "15:00", "new_end_time": "16:00"})
			},
			date:         "2026-01-21",
			wantPreview:  []string{"2026-01-21"},
			wantCalendar: []string{"15:00 instructor cancelled"},
		},
		{
			name: "someone_elses_schedule",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				bt.addEvent(t, 8, bt.w.facAdmin.ID, "DTSTART;TZID=America/Chicago:20260105T130000\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=8")
			},
			date:         "2026-01-19",
			wantPreview:  []string{"2026-01-19"},
			wantCalendar: []string{"09:00 instructor cancelled", "13:00 facadmin live"},
		},
		{
			name: "completed_class",
			setup: func(t *testing.T, bt *bulkCancelTest) {
				require.NoError(t, bt.srv.store.Exec(`UPDATE program_class_cohorts SET status = 'Completed' WHERE id = 1`).Error)
			},
			date:         "2026-01-19",
			wantPreview:  nil,
			wantCalendar: []string{"09:00 instructor live"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bt := newBulkCancelTest(t)
			tt.setup(t, bt)

			require.Equal(t, tt.wantPreview, bt.previewDates(t, tt.date), "preview")
			bt.bulkCancel(t, tt.date, tt.date)
			require.Equal(t, tt.wantCalendar, bt.calendar(t, tt.date), "calendar")
		})
	}
}

// TestBulkCancelSessionsSkipsCancelled checks that a bulk cancel skips a
// session that is already cancelled, by the Sessions tab or by an earlier bulk
// cancel, rather than cancelling it a second time.
func TestBulkCancelSessionsSkipsCancelled(t *testing.T) {
	bt := newBulkCancelTest(t)

	tests := []struct {
		name        string
		date        string
		cancelFirst bool
	}{
		// seedPrograms cancels January 12 the way the Sessions tab does.
		{"cancelled_from_sessions_tab", "2026-01-12", false},
		{"cancelled_by_bulk_cancel", "2026-01-19", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.cancelFirst {
				bt.bulkCancel(t, tt.date, tt.date)
			}
			var before, after int64
			require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventOverride{}).Count(&before).Error)

			got := bt.bulkCancel(t, tt.date, tt.date)

			require.Zero(t, got.SessionCount)
			require.Equal(t, 1, got.AlreadyCancelledCount)
			require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventOverride{}).Count(&after).Error)
			require.Equal(t, before, after, "overrides")
		})
	}
}

// TestBulkCancelSessionsCleanup checks that a bulk cancel keeps the cancelled
// sessions' attendance (EN-378) and moves the class's end date to its last
// remaining session, as the Sessions tab does.
func TestBulkCancelSessionsCleanup(t *testing.T) {
	bt := newBulkCancelTest(t)

	attendance := func(date string) int64 {
		var count int64
		require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventAttendance{}).Where("event_id = 1 AND date = ?", date).Count(&count).Error)
		return count
	}
	// Class 1 has attendance for January 5 and 19.
	before := attendance("2026-01-19")
	require.NotZero(t, before)

	bt.bulkCancel(t, "2026-01-19", "2026-02-23")

	require.Equal(t, before, attendance("2026-01-19"), "attendance on a cancelled date")
	require.EqualValues(t, 2, attendance("2026-01-05"))

	var class models.ProgramClassCohort
	require.NoError(t, bt.srv.store.First(&class, 1).Error)
	require.NotNil(t, class.EndDt)
	require.True(t, class.EndDt.Equal(time.Date(2026, 1, 5, 9, 0, 0, 0, bt.chicago)), "end date %s", class.EndDt)
}

// TestBulkCancelSessionsAttendanceDate checks that attendance is refused on
// the day of an evening session bulk cancel cancelled, and still taken on the
// next day's live session. Older bulk cancels saved the session in UTC, whose
// date is the next day, so the check reads those in the caller's time zone.
func TestBulkCancelSessionsAttendanceDate(t *testing.T) {
	tests := []struct {
		name   string
		cancel func(t *testing.T, bt *bulkCancelTest)
	}{
		{"bulk_cancel", func(t *testing.T, bt *bulkCancelTest) {
			bt.bulkCancel(t, "2026-01-21", "2026-01-21")

			var rule string
			require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventOverride{}).
				Where("event_id = 4 AND is_cancelled = ?", true).Select("override_rrule").Scan(&rule).Error)
			require.Equal(t, "DTSTART;TZID=America/Chicago:20260121T190000\nRRULE:FREQ=DAILY;COUNT=1", rule, "saved as the Sessions tab saves it")
		}},
		{"older_bulk_cancel_saved_in_utc", func(t *testing.T, bt *bulkCancelTest) {
			require.NoError(t, bt.srv.store.Create(&models.ProgramClassEventOverride{
				EventID:       4,
				OverrideRrule: "DTSTART:20260122T010000Z\nRRULE:FREQ=DAILY;COUNT=1",
				Duration:      "1h",
				IsCancelled:   true,
				Reason:        models.StringPtr("Instructor unavailable"),
			}).Error)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bt := newBulkCancelTest(t)
			// Wednesday and Thursday evenings. In UTC, Wednesday's falls on Thursday.
			bt.addEvent(t, 4, bt.w.instructor.ID, "DTSTART;TZID=America/Chicago:20260107T190000\nRRULE:FREQ=WEEKLY;BYDAY=WE,TH;COUNT=16")

			tt.cancel(t, bt)

			attend := func(date string) routeResponse {
				return call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodPost, "/api/program-classes/1/events/4/attendance",
					[]map[string]any{{"user_id": bt.w.resident.ID, "date": date, "attendance_status": "present"}})
			}
			resp := attend("2026-01-21")
			require.Equal(t, http.StatusConflict, resp.status, "cancelled Wednesday: %s", resp.body)
			resp = attend("2026-01-22")
			require.Equal(t, http.StatusOK, resp.status, "live Thursday: %s", resp.body)
		})
	}
}

// TestRestoreSessionAttendance checks the attendance left after a session's
// change is undone from the Sessions tab. Restoring a cancelled session keeps
// it: bulk cancel keeps attendance (EN-378). Removing another change clears
// the session's own day, read in the facility's time zone, even when the
// change was saved in UTC, whose date is the next day for an evening session.
func TestRestoreSessionAttendance(t *testing.T) {
	// Wednesday and Thursday evenings. In UTC, Wednesday's falls on Thursday.
	const evenings = "DTSTART;TZID=America/Chicago:20260107T190000\nRRULE:FREQ=WEEKLY;BYDAY=WE,TH;COUNT=16"
	attend := func(t *testing.T, bt *bulkCancelTest, eventID uint, date string) {
		t.Helper()
		resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodPost, fmt.Sprintf("/api/program-classes/1/events/%d/attendance", eventID),
			[]map[string]any{{"user_id": bt.w.resident.ID, "date": date, "attendance_status": "present"}})
		require.Equal(t, http.StatusOK, resp.status, resp.body)
	}
	save := func(t *testing.T, bt *bulkCancelTest, override models.ProgramClassEventOverride) uint {
		t.Helper()
		require.NoError(t, bt.srv.store.Create(&override).Error)
		return override.ID
	}

	tests := []struct {
		name string
		// setup changes a session of eventID and returns the override to remove.
		setup   func(t *testing.T, bt *bulkCancelTest) uint
		eventID uint
		// want is the attendance records on each date afterwards.
		want map[string]int64
	}{
		{"restore_bulk_cancelled_session", func(t *testing.T, bt *bulkCancelTest) uint {
			// seedPrograms records attendance for January 19.
			bt.bulkCancel(t, "2026-01-19", "2026-01-19")
			var id uint
			require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventOverride{}).
				Where("event_id = 1 AND override_rrule = ?", "DTSTART;TZID=America/Chicago:20260119T090000\nRRULE:FREQ=DAILY;COUNT=1").
				Select("id").Scan(&id).Error)
			require.NotZero(t, id)
			return id
		}, 1, map[string]int64{"2026-01-19": 1}},
		{"restore_older_bulk_cancel_saved_in_utc", func(t *testing.T, bt *bulkCancelTest) uint {
			bt.addEvent(t, 4, bt.w.instructor.ID, evenings)
			id := save(t, bt, models.ProgramClassEventOverride{EventID: 4, OverrideRrule: "DTSTART:20260122T010000Z\nRRULE:FREQ=DAILY;COUNT=1",
				Duration: "1h", IsCancelled: true, Reason: models.StringPtr("Instructor unavailable")})
			attend(t, bt, 4, "2026-01-22")
			return id
		}, 4, map[string]int64{"2026-01-22": 1}},
		{
			// Restoring it undoes the move too, so January 21 has no session.
			"restore_bulk_cancelled_moved_session", func(t *testing.T, bt *bulkCancelTest) uint {
				bt.changeSession(t, 1, map[string]any{"date": "2026-01-19", "new_date": "2026-01-21", "new_start_time": "15:00", "new_end_time": "16:00"})
				attend(t, bt, 1, "2026-01-21")
				bt.bulkCancel(t, "2026-01-21", "2026-01-21")
				var id uint
				require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventOverride{}).
					Where("event_id = 1 AND linked_override_event_id IS NOT NULL AND is_cancelled = ?", true).Select("id").Scan(&id).Error)
				require.NotZero(t, id)
				return id
			}, 1, map[string]int64{"2026-01-21": 0},
		},
		{"remove_room_change_saved_in_utc", func(t *testing.T, bt *bulkCancelTest) uint {
			bt.addEvent(t, 4, bt.w.instructor.ID, evenings)
			id := save(t, bt, models.ProgramClassEventOverride{EventID: 4, OverrideRrule: "DTSTART:20260122T010000Z\nRRULE:FREQ=DAILY;COUNT=1",
				Duration: "1h", RoomID: models.UintPtr(2)})
			attend(t, bt, 4, "2026-01-21")
			attend(t, bt, 4, "2026-01-22")
			return id
		}, 4, map[string]int64{"2026-01-21": 0, "2026-01-22": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bt := newBulkCancelTest(t)
			overrideID := tt.setup(t, bt)

			resp := call(t, bt.ts, bt.client, bt.w.claims(bt.w.facAdmin), http.MethodDelete, fmt.Sprintf("/api/program-classes/1/events/%d", overrideID), nil)
			require.Equal(t, http.StatusNoContent, resp.status, resp.body)

			for date, want := range tt.want {
				var count int64
				require.NoError(t, bt.srv.store.Model(&models.ProgramClassEventAttendance{}).Where("event_id = ? AND date = ?", tt.eventID, date).Count(&count).Error)
				require.Equal(t, want, count, "attendance on %s", date)
			}
		})
	}
}

// TestEveningSessionClassDates checks that changing a class's sessions sets
// its start and end dates to the days of its first and last sessions in the
// schedule's time zone, when they are in the evening, whose UTC date is the
// next day. Postgres keeps only the date of the time in its own zone, so the
// test reads the dates the same way.
func TestEveningSessionClassDates(t *testing.T) {
	const (
		chicagoRule = "DTSTART;TZID=America/Chicago:20260105T190000\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=8"
		// As Reschedule series saves it: TZID=Local, meaning the caller's time
		// zone, not the server's.
		localRule = "DTSTART;TZID=Local:20260105T190000\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=8"
	)
	tests := []struct {
		name      string
		rule      string
		change    func(t *testing.T, bt *bulkCancelTest)
		wantStart string
		wantEnd   string
	}{
		{"cancel_last_from_sessions_tab", chicagoRule, func(t *testing.T, bt *bulkCancelTest) {
			bt.changeSession(t, 1, map[string]any{"date": "2026-02-23", "is_cancelled": true, "reason": "Instructor unavailable"})
		}, "2026-01-05", "2026-02-16"},
		{"cancel_last_by_bulk_cancel", chicagoRule, func(t *testing.T, bt *bulkCancelTest) {
			bt.bulkCancel(t, "2026-02-23", "2026-02-23")
		}, "2026-01-05", "2026-02-16"},
		{"cancel_last_saved_in_local_time", localRule, func(t *testing.T, bt *bulkCancelTest) {
			bt.bulkCancel(t, "2026-02-23", "2026-02-23")
		}, "2026-01-05", "2026-02-16"},
		{"move_last_to_a_later_evening", chicagoRule, func(t *testing.T, bt *bulkCancelTest) {
			bt.changeSession(t, 1, map[string]any{"date": "2026-02-23", "new_date": "2026-02-24", "new_start_time": "19:00", "new_end_time": "20:00"})
		}, "2026-01-05", "2026-02-24"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bt := newBulkCancelTest(t)
			require.NoError(t, bt.srv.store.Exec(`UPDATE program_class_events SET recurrence_rule = ? WHERE id = 1`, tt.rule).Error)

			tt.change(t, bt)

			var class models.ProgramClassCohort
			require.NoError(t, bt.srv.store.First(&class, 1).Error)
			require.NotNil(t, class.EndDt)
			require.Equal(t, tt.wantStart, class.StartDt.Format("2006-01-02"), "start date")
			require.Equal(t, tt.wantEnd, class.EndDt.Format("2006-01-02"), "end date")
		})
	}
}

// TestClassDatesEastOfUTC checks that cancelling a class's last session moves
// its end date back to the first when the schedule is east of UTC and the
// first session starts before midnight UTC on its date. Postgres reads start_dt
// back as midnight UTC, so the test saves it that way.
func TestClassDatesEastOfUTC(t *testing.T) {
	bt := newBulkCancelTest(t)
	// Mondays at 00:30 in Tokyo, which in UTC is Sunday afternoon.
	require.NoError(t, bt.srv.store.Exec(`UPDATE program_class_events SET recurrence_rule = ? WHERE id = 1`,
		"DTSTART;TZID=Asia/Tokyo:20260119T003000\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=2").Error)
	require.NoError(t, bt.srv.store.Exec(`UPDATE program_class_cohorts SET start_dt = '2026-01-19', end_dt = '2026-01-26' WHERE id = 1`).Error)

	tokyo := bt.w.claims(bt.w.facAdmin)
	tokyo.TimeZone = "Asia/Tokyo"
	resp := call(t, bt.ts, bt.client, tokyo, http.MethodPatch, "/api/program-classes/1/events/1",
		map[string]any{"date": "2026-01-26", "is_cancelled": true, "reason": "Instructor unavailable"})
	require.Equal(t, http.StatusOK, resp.status, resp.body)

	var class models.ProgramClassCohort
	require.NoError(t, bt.srv.store.First(&class, 1).Error)
	require.NotNil(t, class.EndDt)
	require.Equal(t, "2026-01-19", class.EndDt.Format("2006-01-02"), "end date")
}

// The class-enrollments DELETE route is gone. It deleted the enrollment whose
// own id matched the class id in the path, whatever class that enrollment was
// in: here enrollment 2, which is in class 1.
func TestDeleteClassEnrollmentsRouteRemoved(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	resp := call(t, ts, client, w.claims(w.deptAdmin), http.MethodDelete, "/api/programs/2/classes/2/enrollments", nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)

	var count int64
	require.NoError(t, srv.store.Model(&models.ProgramClassEnrollment{}).Where("id = ? AND cohort_id = ?", 2, 1).Count(&count).Error)
	require.EqualValues(t, 1, count, "enrollment 2 in class 1 was deleted")
}

// The per-class missing-attendance route is gone. No screen called it, and it
// always answered 500. The facility-wide count the dashboard reads stays.
func TestClassMissingAttendanceRouteRemoved(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	facAdmin := w.claims(w.facAdmin)

	resp := call(t, ts, client, facAdmin, http.MethodGet, "/api/program-classes/1/missing-attendance", nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)

	resp = call(t, ts, client, facAdmin, http.MethodGet, "/api/program-classes/missing-attendance", nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
}

// sortArrays orders every JSON array by its elements' JSON, so a route whose
// row order isn't fixed compares the same on every run.
func sortArrays(t *testing.T, body string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return body
	}
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				v[k] = walk(x)
			}
		case []any:
			keys := make([]string, len(v))
			for i, x := range v {
				v[i] = walk(x)
				b, err := json.Marshal(v[i])
				require.NoError(t, err)
				keys[i] = string(b)
			}
			sort.Sort(byKey{keys, v})
		}
		return v
	}
	out, err := json.Marshal(walk(v))
	require.NoError(t, err)
	return string(out)
}

type byKey struct {
	keys []string
	vals []any
}

func (b byKey) Len() int           { return len(b.keys) }
func (b byKey) Less(i, j int) bool { return b.keys[i] < b.keys[j] }
func (b byKey) Swap(i, j int) {
	b.keys[i], b.keys[j] = b.keys[j], b.keys[i]
	b.vals[i], b.vals[j] = b.vals[j], b.vals[i]
}

// newRouteTest starts the routes on an empty test database, with the fake LMS
// as the providers' API and the fake Provider Platforms answering from the
// same database. Its client doesn't follow redirects, so a test sees the
// redirect a route answers with.
func newRouteTest(t *testing.T) (*httptest.Server, *http.Client, *server, *httptest.Server) {
	t.Helper()
	lms := newFakeLMS(t)
	gdb := testutil.NewDB(t)
	srv := &server{
		store:             database.NewDB(gdb),
		Client:            lms.Client(),
		providerPlatforms: testutil.StartFakeProviderPlatforms(t, gdb),
		facilityFeatures:  testutil.FeaturesOn{},
	}
	ts := httptest.NewServer(srv.newRouter(testutil.Login))
	t.Cleanup(ts.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return ts, client, srv, lms
}

// newCoreClient is how core asks srv, over HTTP with the contracts client.
func newCoreClient(t *testing.T, srv *server) *programs.Client {
	t.Helper()
	const token = "core-token"
	ts := httptest.NewServer(programs.NewHandler(newAPI(srv), token))
	t.Cleanup(ts.Close)
	return programs.NewClient(ts.URL, token, nil)
}

// deactivate does what core does when an admin deactivates a user: it marks
// the user deactivated and asks Programs to withdraw their enrollments.
func deactivate(t *testing.T, db *database.DB, core *programs.Client, userID uint) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE users SET deactivated_at = ? WHERE id = ?`, time.Now(), userID).Error)
	require.NoError(t, core.WithdrawEnrollments(t.Context(), userID))
}

// routeResponse is a route's answer.
type routeResponse struct {
	status int
	body   string
}

// call sends a request as c, with body as JSON unless it is nil.
func call(t *testing.T, ts *httptest.Server, client *http.Client, c *identity.Claims, method, path string, body any) routeResponse {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, reqBody)
	require.NoError(t, err)
	claims, err := json.Marshal(c)
	require.NoError(t, err)
	req.Header.Set(testutil.ClaimsHeader, string(claims))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return routeResponse{status: resp.StatusCode, body: string(b)}
}

// message is the "message" of a JSON answer.
func message(t *testing.T, resp routeResponse) string {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	return body.Message
}

// withFeatures returns the claims with every feature on except the ones left
// out.
func withFeatures(c *identity.Claims, off ...features.Access) *identity.Claims {
	cp := *c
	cp.FeatureAccess = []features.Access{}
	for _, f := range features.All {
		if !slices.Contains(off, f) {
			cp.FeatureAccess = append(cp.FeatureAccess, f)
		}
	}
	return &cp
}

// timeKey matches the JSON fields that hold a time that changes every run.
var timeKey = regexp.MustCompile(`(_at|_ts)$`)

// expectGolden compares body with testdata/routes/<name>.golden. A JSON body
// is compared after indenting it and replacing its times with "<time>".
func expectGolden(t *testing.T, name, body string) {
	t.Helper()
	got := normalizeBody(t, body)
	path := filepath.Join("testdata", "routes", name+".golden")
	if *updateGolden {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "missing saved response; run with -update to create it")
	require.Equal(t, string(want), got)
}

func normalizeBody(t *testing.T, body string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return body
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(maskTimes(v)))
	return buf.String()
}

// maskTimes replaces every time with "<time>", except a zero time, which is
// kept because it shows a field the route never set.
func maskTimes(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if s, ok := x.(string); ok && timeKey.MatchString(k) && !strings.HasPrefix(s, "0001-01-01") {
				v[k] = "<time>"
			} else {
				v[k] = maskTimes(x)
			}
		}
	case []any:
		for i, x := range v {
			v[i] = maskTimes(x)
		}
	}
	return v
}

// TestProgramInFacilityIgnoresRemovedLink verifies that a program removed from
// the admin's facility no longer passes the facility check.
func TestProgramInFacilityIgnoresRemovedLink(t *testing.T) {
	_, _, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	allow := srv.programInFacility("")
	r := httptest.NewRequest(http.MethodGet, "/api/programs/2/classes/outcomes", nil)
	r.SetPathValue("program_id", "2")
	claims := w.claims(w.facAdmin)

	require.True(t, allow(r, claims))
	require.NoError(t, srv.store.Where("program_id = ? AND facility_id = ?", 2, w.north.ID).Delete(&models.FacilitiesPrograms{}).Error)
	require.False(t, allow(r, claims))
}

// Every route names a known screen and action, so none goes unchecked once
// its screen's permissions are switched on, and one that didn't would stop
// startup.
func TestEveryRouteNamesItsPermission(t *testing.T) {
	actions := []permissions.Action{permissions.View, permissions.Add, permissions.Edit, permissions.Delete}
	for _, rt := range (&server{}).routes() {
		require.Contains(t, permissions.All, rt.Screen, rt.Pattern)
		require.Contains(t, actions, rt.Action, rt.Pattern)
	}
	for _, rt := range []route{
		{Pattern: "GET /x", Handler: http.NotFoundHandler(), Action: permissions.View},
		{Pattern: "GET /x", Handler: http.NotFoundHandler(), Screen: "nope", Action: permissions.View},
		{Pattern: "GET /x", Handler: http.NotFoundHandler(), Screen: permissions.Programs},
		{Pattern: "GET /x", Handler: http.NotFoundHandler(), Screen: permissions.Programs, Action: "export"},
		{Pattern: "GET /x", Handler: http.NotFoundHandler(), Screen: permissions.Programs, Action: permissions.View, OrScreen: "nope"},
	} {
		require.Panics(t, func() { requirePermission(rt) }, "screen %q action %q second screen %q", rt.Screen, rt.Action, rt.OrScreen)
	}
}

// Once a screen's permissions are on, an admin may do only what their groups
// allow there. Until then, and for system admins and residents, routes answer
// as before, and the route's other checks still run.
func TestRoutePermissions(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	// as is c with these grants and the Programs screen's permissions on.
	as := func(c *identity.Claims, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c.Permissions = grants
		c.EnforcedScreens = []permissions.Screen{permissions.Programs}
		return c
	}
	none := map[permissions.Screen]permissions.Grant{}
	viewOnly := map[permissions.Screen]permissions.Grant{permissions.Programs: {}}
	canAdd := map[permissions.Screen]permissions.Grant{permissions.Programs: {Add: true}}
	allButPrograms := map[permissions.Screen]permissions.Grant{permissions.Classes: {Add: true, Edit: true, Delete: true}}
	sysAdmin := w.claims(w.deptAdmin)
	sysAdmin.Role = users.SystemAdmin
	switchedOff := w.claims(w.facAdmin)

	tests := []struct {
		name   string
		claims *identity.Claims
		method string
		path   string
		action permissions.Action // what a denied request was refused
		status int
	}{
		{"no grant can't view", as(w.claims(w.facAdmin), none), http.MethodGet, "/api/programs/1", permissions.View, http.StatusForbidden},
		{"a view grant can view", as(w.claims(w.facAdmin), viewOnly), http.MethodGet, "/api/programs/1", "", http.StatusOK},
		{"a view grant can't add", as(w.claims(w.facAdmin), viewOnly), http.MethodPost, "/api/programs", permissions.Add, http.StatusForbidden},
		{"a view grant can't delete", as(w.claims(w.deptAdmin), viewOnly), http.MethodDelete, "/api/programs/1", permissions.Delete, http.StatusForbidden},
		{"an add grant can't edit", as(w.claims(w.facAdmin), canAdd), http.MethodPatch, "/api/programs/2/status", permissions.Edit, http.StatusForbidden},
		{"an add grant can add", as(w.claims(w.facAdmin), canAdd), http.MethodPost, "/api/programs", "", http.StatusBadRequest},
		{"another screen's grant doesn't count", as(w.claims(w.facAdmin), allButPrograms), http.MethodGet, "/api/programs/1", permissions.View, http.StatusForbidden},
		{"a screen still off isn't checked", as(w.claims(w.facAdmin), none), http.MethodGet, "/api/rooms", "", http.StatusOK},
		{"switched off, it answers as before", switchedOff, http.MethodGet, "/api/programs/1", "", http.StatusOK},
		{"system admins aren't governed", as(sysAdmin, none), http.MethodGet, "/api/programs/1", "", http.StatusOK},
		{"residents aren't governed", as(w.claims(w.resident), none), http.MethodGet, "/api/programs", "", http.StatusOK},
		{"the admin check still runs first", as(w.claims(w.resident), none), http.MethodPost, "/api/programs", "", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, tt.method, tt.path, map[string]any{})
			require.Equal(t, tt.status, resp.status, resp.body)
			if tt.action != "" {
				require.Equal(t, "You don't have permission to do this", message(t, resp))
				var body resource[permissionDenied]
				require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
				require.Equal(t, permissionDenied{Screen: permissions.Programs, Action: tt.action}, body.Data)
			}
		})
	}
}

// One save both takes attendance and changes it, so a new record takes
// Attendance's Add and an existing one its Edit. A save that needs either and
// lacks it changes nothing. A deleted record marked again counts as new.
func TestSaveAttendancePermission(t *testing.T) {
	const path = "/api/program-classes/1/events/1/attendance"
	attendance := []permissions.Screen{permissions.Attendance}
	grant := func(g permissions.Grant) map[permissions.Screen]permissions.Grant {
		return map[permissions.Screen]permissions.Grant{permissions.Attendance: g}
	}
	viewOnly, addOnly, editOnly, addEdit := grant(permissions.Grant{}), grant(permissions.Grant{Add: true}), grant(permissions.Grant{Edit: true}), grant(permissions.Grant{Add: true, Edit: true})

	tests := []struct {
		name     string
		on       []permissions.Screen
		grants   map[permissions.Screen]permissions.Grant
		sysAdmin bool
		deleted  bool // the resident's 2026-01-19 record was deleted first
		save     []string
		denied   permissions.Action
	}{
		{"add can take new attendance", attendance, addOnly, false, false, []string{"2026-01-26"}, ""},
		{"add can't change attendance", attendance, addOnly, false, false, []string{"2026-01-05"}, permissions.Edit},
		{"add can't change attendance alongside new", attendance, addOnly, false, false, []string{"2026-01-26", "2026-01-05"}, permissions.Edit},
		{"add can mark a deleted record again", attendance, addOnly, false, true, []string{"2026-01-19"}, ""},
		{"edit can change attendance", attendance, editOnly, false, false, []string{"2026-01-05"}, ""},
		{"edit can't take new attendance", attendance, editOnly, false, false, []string{"2026-01-26"}, permissions.Add},
		{"view can't take attendance", attendance, viewOnly, false, false, []string{"2026-01-26"}, permissions.Add},
		{"add and edit can do both", attendance, addEdit, false, false, []string{"2026-01-26", "2026-01-05"}, ""},
		{"switched off, it answers as before", nil, viewOnly, false, false, []string{"2026-01-05"}, ""},
		{"system admins aren't governed", attendance, nil, true, false, []string{"2026-01-05"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, client, srv, lms := newRouteTest(t)
			w := seedPrograms(t, srv.store, lms)
			c := w.claims(w.facAdmin)
			c.EnforcedScreens, c.Permissions = tt.on, tt.grants
			if tt.sysAdmin {
				c.Role = users.SystemAdmin
			}
			if tt.deleted {
				require.NoError(t, srv.store.Where("event_id = 1 AND user_id = ? AND date = '2026-01-19'", w.resident.ID).Delete(&models.ProgramClassEventAttendance{}).Error)
			}
			statuses := func() map[string]string {
				var rows []models.ProgramClassEventAttendance
				require.NoError(t, srv.store.Where("event_id = 1 AND user_id = ?", w.resident.ID).Find(&rows).Error)
				got := map[string]string{}
				for _, r := range rows {
					got[r.Date] = string(r.AttendanceStatus)
				}
				return got
			}
			before := statuses()
			body := []map[string]any{}
			for _, date := range tt.save {
				body = append(body, map[string]any{"user_id": w.resident.ID, "date": date, "attendance_status": "absent_excused"})
			}

			resp := call(t, ts, client, c, http.MethodPost, path, body)
			if tt.denied != "" {
				require.Equal(t, http.StatusForbidden, resp.status, resp.body)
				var denied resource[permissionDenied]
				require.NoError(t, json.Unmarshal([]byte(resp.body), &denied))
				require.Equal(t, permissionDenied{Screen: permissions.Attendance, Action: tt.denied}, denied.Data)
				require.Equal(t, before, statuses())
				return
			}
			require.Equal(t, http.StatusOK, resp.status, resp.body)
			for _, date := range tt.save {
				require.Equal(t, "absent_excused", statuses()[date], date)
			}
		})
	}
}

// The room and instructor lists and the bulk cancel preview fill forms on both
// Classes and Schedule, so viewing either screen allows them. Adding a room
// still takes Classes.
func TestSharedListPermissions(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	both := []permissions.Screen{permissions.Classes, permissions.Schedule}
	classesOn := []permissions.Screen{permissions.Classes}
	none := map[permissions.Screen]permissions.Grant{}
	classes := map[permissions.Screen]permissions.Grant{permissions.Classes: {}}
	schedule := map[permissions.Screen]permissions.Grant{permissions.Schedule: {}}
	allSchedule := map[permissions.Screen]permissions.Grant{permissions.Schedule: {Add: true, Edit: true, Delete: true}}

	as := func(on []permissions.Screen, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c := w.claims(w.facAdmin)
		c.EnforcedScreens, c.Permissions = on, grants
		return c
	}
	lists := []string{
		"/api/rooms",
		fmt.Sprintf("/api/program-facilities/%d/instructors", w.facAdmin.FacilityID),
		fmt.Sprintf("/api/instructors/%d/classes?start_date=2026-01-01&end_date=2026-01-31", w.facAdmin.ID),
	}
	tests := []struct {
		name   string
		claims *identity.Claims
		status int
	}{
		{"Classes alone", as(both, classes), http.StatusOK},
		{"Schedule alone", as(both, schedule), http.StatusOK},
		{"neither", as(both, none), http.StatusForbidden},
		{"neither, with Schedule still off", as(classesOn, none), http.StatusOK},
	}
	for _, tt := range tests {
		for _, path := range lists {
			t.Run(tt.name+" "+path, func(t *testing.T) {
				resp := call(t, ts, client, tt.claims, http.MethodGet, path, nil)
				require.Equal(t, tt.status, resp.status, resp.body)
			})
		}
	}

	resp := call(t, ts, client, as(both, allSchedule), http.MethodPost, "/api/rooms", map[string]any{"name": "Room 1"})
	require.Equal(t, http.StatusForbidden, resp.status, resp.body)
}

// Calendars don't name the residents in a class: they take only Schedule's
// permission, not Enrollments'. A resident still sees only the classes they're
// enrolled in.
func TestCalendarsLeaveOutResidents(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	const january = "?start_dt=2026-01-01&end_dt=2026-02-01"

	tests := []struct {
		name       string
		user       *models.User
		path       string
		wantEvents bool
	}{
		{"an admin's", w.facAdmin, "/api/admin-calendar", true},
		{"an enrolled resident's", w.resident, "/api/student-calendar", true},
		{"a resident's who isn't enrolled", w.newbie, "/api/student-calendar", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, w.claims(tt.user), http.MethodGet, tt.path+january, nil)
			require.Equal(t, http.StatusOK, resp.status, resp.body)
			var body resource[[]map[string]any]
			require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
			require.Equal(t, tt.wantEvents, len(body.Data) > 0, resp.body)
			seen := map[string]bool{}
			for _, e := range body.Data {
				require.NotContains(t, e, "enrolled_users")
				// Joining enrollments without grouping would repeat a session
				// for each resident.
				key := fmt.Sprint(e["id"], e["start"])
				require.False(t, seen[key], "session listed twice: %s", key)
				seen[key] = true
			}
			require.NotContains(t, resp.body, "Doe, John")
		})
	}
}

// A class's enrollment records take Enrollments' permission, even on the
// class routes, which take Classes'. Its totals don't. Permissions don't
// govern residents, so they never get the records: they're other residents'.
func TestClassEnrollmentRecordsPermission(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	both := []permissions.Screen{permissions.Classes, permissions.Enrollments}
	classes := map[permissions.Screen]permissions.Grant{permissions.Classes: {Add: true, Edit: true, Delete: true}}
	classesAndEnrollments := map[permissions.Screen]permissions.Grant{permissions.Classes: {}, permissions.Enrollments: {}}
	as := func(on []permissions.Screen, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c := w.claims(w.facAdmin)
		c.EnforcedScreens, c.Permissions = on, grants
		return c
	}
	sysAdmin := as(both, nil)
	sysAdmin.Role = users.SystemAdmin

	tests := []struct {
		name        string
		claims      *identity.Claims
		wantRecords bool
	}{
		{"Classes alone", as(both, classes), false},
		{"Classes and Enrollments", as(both, classesAndEnrollments), true},
		{"Enrollments still off", as([]permissions.Screen{permissions.Classes}, classes), true},
		{"a system admin", sysAdmin, true},
		{"a resident in the class", w.claims(w.resident), false},
		{"a resident who isn't in the class", w.claims(w.newbie), false},
	}
	type class struct {
		ID          uint             `json:"id"`
		Enrolled    int              `json:"enrolled"`
		Enrollments []map[string]any `json:"enrollments"`
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, http.MethodGet, "/api/program-classes/1", nil)
			require.Equal(t, http.StatusOK, resp.status, resp.body)
			var one resource[class]
			require.NoError(t, json.Unmarshal([]byte(resp.body), &one))

			// Facility admins get their own facility's classes either way.
			resp = call(t, ts, client, tt.claims, http.MethodGet, "/api/program-classes?facility=all", nil)
			require.Equal(t, http.StatusOK, resp.status, resp.body)
			var list resource[[]class]
			require.NoError(t, json.Unmarshal([]byte(resp.body), &list))
			i := slices.IndexFunc(list.Data, func(c class) bool { return c.ID == 1 })
			require.NotEqual(t, -1, i, resp.body)

			for _, c := range []class{one.Data, list.Data[i]} {
				require.Equal(t, 3, c.Enrolled)
				require.NotNil(t, c.Enrollments)
				require.Equal(t, tt.wantRecords, len(c.Enrollments) > 0)
			}
			if !tt.wantRecords {
				for _, c := range list.Data {
					require.Empty(t, c.Enrollments, "class %d", c.ID)
				}
			}
		})
	}
}

// A class's sessions say whether attendance was taken, but who attended takes
// Attendance's permission, as does asking about one resident. Taking
// attendance starts from the sessions, so viewing Attendance allows them too.
// A resident gets only their own attendance.
func TestSessionAttendancePermission(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	both := []permissions.Screen{permissions.Schedule, permissions.Attendance}
	schedule := map[permissions.Screen]permissions.Grant{permissions.Schedule: {Add: true, Edit: true, Delete: true}}
	attendance := map[permissions.Screen]permissions.Grant{permissions.Attendance: {}}
	as := func(on []permissions.Screen, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c := w.claims(w.facAdmin)
		c.EnforcedScreens, c.Permissions = on, grants
		return c
	}
	sysAdmin := as(both, nil)
	sysAdmin.Role = users.SystemAdmin
	everyone := []uint{w.resident.ID, w.mmajor.ID}

	const sessions = "/api/program-classes/1/events?month=1&year=2026"
	oneResident := fmt.Sprintf("%s&user_id=%d", sessions, w.resident.ID)
	tests := []struct {
		name      string
		claims    *identity.Claims
		path      string
		status    int
		wantUsers []uint // whose records there are
	}{
		{"Schedule alone", as(both, schedule), sessions, http.StatusOK, nil},
		{"Schedule alone, one resident", as(both, schedule), oneResident, http.StatusForbidden, nil},
		{"Schedule alone, one resident's dates", as(both, schedule), oneResident + "&dates=true", http.StatusForbidden, nil},
		{"Attendance alone", as(both, attendance), sessions, http.StatusOK, everyone},
		{"Attendance alone, one resident", as(both, attendance), oneResident, http.StatusOK, []uint{w.resident.ID}},
		{"neither", as(both, nil), sessions, http.StatusForbidden, nil},
		{"Attendance still off", as([]permissions.Screen{permissions.Schedule}, schedule), sessions, http.StatusOK, everyone},
		{"a system admin", sysAdmin, sessions, http.StatusOK, everyone},
		{"a resident", w.claims(w.resident), sessions, http.StatusOK, []uint{w.resident.ID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, http.MethodGet, tt.path, nil)
			require.Equal(t, tt.status, resp.status, resp.body)
			if tt.status != http.StatusOK {
				return
			}
			var body resource[[]struct {
				Date          string `json:"date"`
				HasAttendance bool   `json:"has_attendance"`
				Records       []struct {
					UserID uint `json:"user_id"`
				} `json:"attendance_records"`
			}]
			require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
			var gotUsers []uint
			taken := map[string]bool{}
			for _, session := range body.Data {
				if session.HasAttendance {
					taken[session.Date] = true
				}
				for _, r := range session.Records {
					gotUsers = append(gotUsers, r.UserID)
				}
			}
			slices.Sort(gotUsers)
			require.Equal(t, tt.wantUsers, slices.Compact(gotUsers))
			require.Equal(t, map[string]bool{"2026-01-05": true, "2026-01-19": true}, taken)
		})
	}
}

// A resident's program history is a list of their enrollments, so it needs
// Enrollments. Residents see their own. The query only runs on Postgres, so a
// request that gets past the check fails later here; only the check is tested.
func TestResidentProgramHistoryPermission(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	on := []permissions.Screen{permissions.Programs, permissions.Enrollments}
	as := func(on []permissions.Screen, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c := w.claims(w.facAdmin)
		c.EnforcedScreens, c.Permissions = on, grants
		return c
	}
	sysAdmin := as(on, nil)
	sysAdmin.Role = users.SystemAdmin

	tests := []struct {
		name    string
		claims  *identity.Claims
		refused bool
	}{
		{"Programs alone", as(on, map[permissions.Screen]permissions.Grant{permissions.Programs: {}}), true},
		{"Enrollments", as(on, map[permissions.Screen]permissions.Grant{permissions.Enrollments: {}}), false},
		{"Enrollments still off", as([]permissions.Screen{permissions.Programs}, map[permissions.Screen]permissions.Grant{permissions.Programs: {}}), false},
		{"a system admin", sysAdmin, false},
		{"the resident", w.claims(w.resident), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, http.MethodGet, fmt.Sprintf("/api/program-users/%d/programs", w.resident.ID), nil)
			require.Equal(t, tt.refused, resp.status == http.StatusForbidden, resp.body)
		})
	}
}

// Admins who can't view attendance get a resident's program history without
// it.
func TestHideAttendance(t *testing.T) {
	programs := []models.ResidentProgramClassInfo{{
		EnrollmentStatus: models.Enrolled, PresentAttendance: 3, AbsentAttendance: 1, AttendancePercentage: "75%",
	}}
	hideAttendance(programs)
	require.Equal(t, models.ResidentProgramClassInfo{EnrollmentStatus: models.Enrolled}, programs[0])
}

// An A location, such as Central Office, holds staff, so no program, class or
// room can be put there, even by an admin who works there.
func TestAdminLocationsHoldNoPrograms(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	office, claims := newOfficeAdmin(t, srv, w)

	at := func(path string, facility uint) string { return fmt.Sprintf("%s?facility_id=%d", path, facility) }
	program := func(name string, facilities ...uint) map[string]any {
		body := map[string]any{"name": name, "description": "d", "funding_type": "Other", "is_active": true,
			"program_types": []map[string]any{{"program_type": "Life_Skills"}}, "credit_types": []map[string]any{{"credit_type": "Participation"}}}
		if facilities != nil {
			body["facilities"] = facilities
		}
		return body
	}
	class := map[string]any{"program_id": 1, "name": "Evening", "capacity": 10, "start_dt": "2099-01-05T00:00:00Z"}
	tests := []struct {
		name    string
		method  string
		path    string
		body    any
		allowed bool
	}{
		{"room at an institution", http.MethodPost, at("/api/rooms", w.north.ID), map[string]any{"name": "Room North"}, true},
		{"room at an A location", http.MethodPost, at("/api/rooms", office.ID), map[string]any{"name": "Room Office"}, false},
		{"class at an A location", http.MethodPost, at("/api/classes", office.ID), class, false},
		{"program at an institution", http.MethodPost, "/api/programs", program("Gardening", w.north.ID), true},
		{"program at an A location", http.MethodPost, "/api/programs", program("Cooking", w.north.ID, office.ID), false},
		{"program at a facility that doesn't exist", http.MethodPost, "/api/programs", program("Painting", w.north.ID, 9999), false},
		{"room at a facility that doesn't exist", http.MethodPost, at("/api/rooms", 9999), map[string]any{"name": "Room Nowhere"}, false},
		{"program moved to an A location", http.MethodPatch, "/api/programs/1", program("Adult Literacy", w.north.ID, office.ID), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, claims, tt.method, tt.path, tt.body)
			if tt.allowed {
				require.Less(t, resp.status, 300, resp.body)
				return
			}
			require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
			require.Contains(t, message(t, resp), "institution")
		})
	}
	var linked int64
	require.NoError(t, srv.store.Table("facilities_programs").Where("facility_id = ?", office.ID).Count(&linked).Error)
	require.Zero(t, linked, "programs offered at the A location")

	t.Run("facility lists leave it out", func(t *testing.T) {
		summaries, err := srv.store.GetFacilityHealthSummaries(&models.QueryContext{Ctx: t.Context()}, nil)
		require.NoError(t, err)
		var summaryIDs []uint
		for _, s := range summaries {
			summaryIDs = append(summaryIDs, s.FacilityID)
		}
		require.Contains(t, summaryIDs, w.north.ID)
		require.NotContains(t, summaryIDs, office.ID, "facility health")

		institutions, err := srv.store.GetInstitutionsOrdered()
		require.NoError(t, err)
		var institutionIDs []uint
		for _, f := range institutions {
			institutionIDs = append(institutionIDs, f.ID)
		}
		require.Contains(t, institutionIDs, w.north.ID)
		require.NotContains(t, institutionIDs, office.ID, "Canvas classes by facility")
	})
}

// newOfficeAdmin adds a Central Office A location with an admin there, whose
// claims see every facility.
func newOfficeAdmin(t *testing.T, srv *server, w programsWorld) (*models.Facility, *identity.Claims) {
	t.Helper()
	office := &models.Facility{Name: "Central Office", Timezone: "America/Chicago", LocationType: users.Admin}
	require.NoError(t, srv.store.Create(office).Error)
	officeAdmin := &models.User{Username: "officeadmin", NameFirst: "Test", NameLast: "User", Role: users.FacilityAdmin,
		Email: "officeadmin@example.com", FacilityID: office.ID}
	require.NoError(t, srv.store.Create(officeAdmin).Error)
	claims := w.claims(officeAdmin)
	claims.LocationType = users.Admin
	return office, claims
}

// An admin at an A location has the facility admin role but sees every
// facility, so they get what a department admin gets, not what their own
// location, which holds no programs, would give.
func TestAdminLocationAdminsSeeEveryFacility(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	_, office := newOfficeAdmin(t, srv, w)
	dept := w.claims(w.deptAdmin)
	report := func(body map[string]any) map[string]any {
		body["format"] = "csv"
		body["start_date"] = "2026-01-01T00:00:00Z"
		body["end_date"] = "2026-06-30T00:00:00Z"
		return body
	}
	// The programs table and the facility comparison read with Postgres-only
	// SQL, so on SQLite both admins get its error; the comparison still shows
	// the A admin's facilities reach the query rather than being dropped.
	tests := []struct {
		name         string
		method       string
		path         string
		body         any
		postgresOnly bool
	}{
		{"program stats", http.MethodGet, "/api/programs/stats", nil, false},
		{"a South resident's attendance export", http.MethodGet, fmt.Sprintf("/api/program-users/%d/attendance-export", w.southResident.ID), nil, false},
		{"a statewide report", http.MethodPost, "/api/reports/generate", report(map[string]any{"type": "program_outcomes", "class_status": "All"}), false},
		{"a facility comparison", http.MethodPost, "/api/reports/generate", report(map[string]any{"type": "facility_comparison", "facility_ids": []uint{w.north.ID, w.south.ID}}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := call(t, ts, client, dept, tt.method, tt.path, tt.body)
			if !tt.postgresOnly {
				require.Equal(t, http.StatusOK, want.status, want.body)
			}
			got := call(t, ts, client, office, tt.method, tt.path, tt.body)
			require.Equal(t, want, got)
		})
	}
	t.Run("a department admin can be made a class's instructor", func(t *testing.T) {
		resp := call(t, ts, client, office, http.MethodPatch, "/api/program-classes/1/events/1",
			map[string]any{"date": "2026-02-09", "instructor_id": w.deptAdmin.ID})
		require.Equal(t, http.StatusOK, resp.status, resp.body)
	})
}

// Admins who see every facility cancel an instructor's sessions, and list
// their classes, at the facility they choose; their own facility may hold
// none. An admin at an institution acts at their own, whatever they send.
func TestBulkCancelAtChosenFacility(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	_, office := newOfficeAdmin(t, srv, w)
	classes := func(instructor *models.User, facility string) string {
		return fmt.Sprintf("/api/instructors/%d/classes?start_date=2026-01-01&end_date=2026-01-31%s", instructor.ID, facility)
	}
	cancel := func(instructor *models.User) map[string]any {
		return map[string]any{"instructorId": instructor.ID, "startDate": "2026-01-01", "endDate": "2026-01-31", "reason": "Instructor out sick"}
	}
	north := fmt.Sprintf("&facility_id=%d", w.north.ID)

	t.Run("an A admin must choose a facility", func(t *testing.T) {
		resp := call(t, ts, client, office, http.MethodGet, classes(w.instructor, ""), nil)
		require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
		resp = call(t, ts, client, office, http.MethodPost, "/api/program-classes/bulk-cancel", cancel(w.instructor))
		require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
	})
	t.Run("an A admin lists the classes at the chosen facility", func(t *testing.T) {
		want := call(t, ts, client, w.claims(w.facAdmin), http.MethodGet, classes(w.instructor, ""), nil)
		require.Equal(t, http.StatusOK, want.status, want.body)
		require.Contains(t, want.body, "Reading 101")
		require.Equal(t, want, call(t, ts, client, office, http.MethodGet, classes(w.instructor, north), nil))
	})
	t.Run("an institution admin's choice is ignored", func(t *testing.T) {
		resp := call(t, ts, client, w.claims(w.southAdmin), http.MethodGet,
			classes(w.southAdmin, fmt.Sprintf("&facility_id=%d", w.north.ID)), nil)
		require.Equal(t, http.StatusOK, resp.status, resp.body)
		require.Contains(t, resp.body, "Reading South")
	})
	// Cancelling writes with Postgres-only SQL, so these dates have no
	// sessions: what's checked is that the instructor is found at the chosen
	// facility.
	t.Run("an A admin cancels at the chosen facility", func(t *testing.T) {
		body := cancel(w.instructor)
		body["startDate"], body["endDate"] = "2030-01-01", "2030-01-31"
		resp := call(t, ts, client, office, http.MethodPost, fmt.Sprintf("/api/program-classes/bulk-cancel?facility_id=%d", w.north.ID), body)
		require.Equal(t, http.StatusOK, resp.status, resp.body)
	})
}

// An institution admin manages only programs offered at their facility alone;
// a program shared with other facilities is read-only to them. Admins who see
// every facility choose where a program is offered.
func TestProgramsSharedWithOtherFacilitiesAreReadOnly(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	_, office := newOfficeAdmin(t, srv, w)
	facAdmin, deptAdmin := w.claims(w.facAdmin), w.claims(w.deptAdmin)
	program := func(name string, facilities ...uint) map[string]any {
		body := map[string]any{
			"name": name, "description": "d", "funding_type": "Other", "is_active": true,
			"program_types": []map[string]any{{"program_type": "Life_Skills"}},
			"credit_types":  []map[string]any{{"credit_type": "Participation"}},
		}
		if facilities != nil {
			body["facilities"] = facilities
		}
		return body
	}
	tests := []struct {
		name   string
		claims *identity.Claims
		method string
		path   string
		body   any
		status int
	}{
		{"an institution admin edits a program offered only at their facility", facAdmin, http.MethodPatch, "/api/programs/2", program("Welding"), http.StatusOK},
		{"an institution admin can't share their program", facAdmin, http.MethodPatch, "/api/programs/2", program("Welding", w.north.ID, w.south.ID), http.StatusForbidden},
		{"an institution admin can't edit a shared program", facAdmin, http.MethodPatch, "/api/programs/1", program("Adult Literacy", w.north.ID), http.StatusUnauthorized},
		{"an institution admin can't change a shared program's status", facAdmin, http.MethodPatch, "/api/programs/1/status", map[string]any{"is_active": false}, http.StatusUnauthorized},
		{"an institution admin can't delete a shared program", facAdmin, http.MethodDelete, "/api/programs/1", nil, http.StatusUnauthorized},
		{"an institution admin can't edit another facility's program", facAdmin, http.MethodPatch, "/api/programs/4", program("South Only"), http.StatusUnauthorized},
		{"an institution admin creates at their own facility", facAdmin, http.MethodPost, "/api/programs", program("Gardening"), http.StatusCreated},
		{"an institution admin can't create elsewhere", facAdmin, http.MethodPost, "/api/programs", program("Cooking", w.south.ID), http.StatusForbidden},
		{"an institution admin can't create a shared program", facAdmin, http.MethodPost, "/api/programs", program("Baking", w.north.ID, w.south.ID), http.StatusForbidden},
		{"an A admin must choose a facility", office, http.MethodPost, "/api/programs", program("Painting"), http.StatusBadRequest},
		{"an A admin can't take every facility away", office, http.MethodPatch, "/api/programs/1", program("Adult Literacy"), http.StatusBadRequest},
		{"an A admin edits a shared program", office, http.MethodPatch, "/api/programs/1", program("Adult Literacy", w.north.ID, w.south.ID), http.StatusOK},
		{"a department admin edits a shared program", deptAdmin, http.MethodPatch, "/api/programs/1/status", map[string]any{"is_active": true}, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, tt.method, tt.path, tt.body)
			require.Equal(t, tt.status, resp.status, resp.body)
		})
	}
	offeredAt := func(program string) []uint {
		var ids []uint
		require.NoError(t, srv.store.Table("facilities_programs").
			Where("program_id = (SELECT id FROM programs WHERE name = ?) AND deleted_at IS NULL", program).
			Order("facility_id").Pluck("facility_id", &ids).Error)
		return ids
	}
	require.Equal(t, []uint{w.north.ID}, offeredAt("Welding"), "an edit without facilities keeps the program where it was")
	require.Equal(t, []uint{w.north.ID}, offeredAt("Gardening"))
	require.Equal(t, []uint{w.north.ID, w.south.ID}, offeredAt("Adult Literacy"))
}
