package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/features"
	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/permissions"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/stretchr/testify/require"
)

// costView is a cost route's answer.
func costView(t *testing.T, resp routeResponse) models.ProgramCostView {
	t.Helper()
	var body resource[models.ProgramCostView]
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	return body.Data
}

// costDate is a YYYY-MM-DD date.
func costDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(models.CostDateFormat, s)
	require.NoError(t, err)
	return d
}

// superAdmin is core's SuperAdmin, user 1 at the Default facility.
func superAdmin() *identity.Claims {
	return &identity.Claims{UserID: 1, Username: "SuperAdmin", Role: users.SystemAdmin, FacilityID: 1, TimeZone: "America/Chicago", FeatureAccess: features.All}
}

// A department admin saves a per-seat record for a facility and a statewide
// bulk record, and reads them back.
func TestProgramCostSaveAndRead(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)

	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": w.north.ID, "pricing_method": "per_seat", "start_date": "2026-01-01",
		"seats_purchased": 20, "price_per_seat_cents": 15000,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	perSeat := costView(t, resp)
	require.NotZero(t, perSeat.ID)
	require.Equal(t, uint(1), perSeat.ProgramID)
	require.Equal(t, w.north.ID, *perSeat.FacilityID)
	require.Equal(t, "North", *perSeat.FacilityName)
	require.Equal(t, models.PricingPerSeat, perSeat.PricingMethod)
	require.Equal(t, costDate(t, "2026-01-01"), perSeat.StartDate)
	require.Equal(t, costDate(t, "2026-12-31"), perSeat.EndDate, "end date defaults to 12 months")
	require.Equal(t, int64(300000), perSeat.TotalCents)
	require.Nil(t, perSeat.TotalAmountCents)
	require.Equal(t, models.FederalGrants, perSeat.FundingType, "funding type is the program's")
	require.Equal(t, w.deptAdmin.ID, *perSeat.CreateUserID)

	resp = call(t, ts, client, dept, http.MethodPost, "/api/programs/2/costs", map[string]any{
		"pricing_method": "bulk", "start_date": "2026-01-01", "end_date": "2026-06-30", "total_amount_cents": 500000,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	bulk := costView(t, resp)
	require.Nil(t, bulk.FacilityID, "statewide")
	require.Nil(t, bulk.FacilityName)
	require.Equal(t, int64(500000), bulk.TotalCents)
	require.Equal(t, models.StateGrants, bulk.FundingType)

	resp = call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs/%d", perSeat.ID), nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	require.Equal(t, perSeat.ID, costView(t, resp).ID)

	// A record of another program isn't found under this one.
	resp = call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs/%d", bulk.ID), nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)

	resp = call(t, ts, client, dept, http.MethodGet, "/api/programs/1/costs", nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	var list paginatedResource[models.ProgramCostView]
	require.NoError(t, json.Unmarshal([]byte(resp.body), &list))
	require.Len(t, list.Data, 1)
	require.Equal(t, int64(1), list.Meta.Total)

	resp = call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs?facility_id=%d", w.south.ID), nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	require.NoError(t, json.Unmarshal([]byte(resp.body), &list))
	require.Empty(t, list.Data)

	resp = call(t, ts, client, dept, http.MethodGet, "/api/programs/999/costs", nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)

	// A system admin may use the routes too.
	resp = call(t, ts, client, superAdmin(), http.MethodGet, "/api/programs/1/costs", nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
}

// Records of one program may not share a day with another live record for
// the same facility, or with any record when either is statewide. The 409
// names the records in the way.
func TestProgramCostOverlap(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)
	north, south := w.north.ID, w.south.ID

	create := func(facility *uint, start, end string) routeResponse {
		t.Helper()
		body := map[string]any{"pricing_method": "bulk", "start_date": start, "end_date": end, "total_amount_cents": 1000}
		if facility != nil {
			body["facility_id"] = *facility
		}
		return call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", body)
	}
	conflict := func(resp routeResponse, wants ...string) {
		t.Helper()
		require.Equal(t, http.StatusConflict, resp.status, resp.body)
		msg := message(t, resp)
		for _, want := range wants {
			require.Contains(t, msg, want)
		}
	}

	first := create(&north, "2026-01-01", "2026-12-31")
	require.Equal(t, http.StatusCreated, first.status, first.body)
	firstID := costView(t, first).ID

	conflict(create(&north, "2026-06-01", "2027-05-31"), "North from 2026-01-01 to 2026-12-31",
		"two records for the same facility can't share a day") // the reason is given
	conflict(create(&north, "2026-12-31", "2027-12-30"), "North from 2026-01-01 to 2026-12-31") // the last day is shared
	conflict(create(&north, "2025-01-01", "2026-01-01"), "North from 2026-01-01 to 2026-12-31") // the first day is shared

	resp := create(&south, "2026-01-01", "2026-12-31")
	require.Equal(t, http.StatusCreated, resp.status, "another facility: %s", resp.body)

	resp = create(&north, "2027-01-01", "2027-12-31")
	require.Equal(t, http.StatusCreated, resp.status, "the next day: %s", resp.body)
	nextID := costView(t, resp).ID

	// A statewide record overlaps every facility's.
	conflict(create(nil, "2026-03-01", "2026-03-31"), "North from 2026-01-01 to 2026-12-31", "South from 2026-01-01 to 2026-12-31",
		"a statewide record covers every facility")

	// And a facility's record overlaps a statewide one.
	resp = create(nil, "2030-01-01", "2030-12-31")
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	conflict(create(&south, "2030-06-01", "2030-06-30"), "Statewide from 2030-01-01 to 2030-12-31")

	// Moving a record onto another is refused, and nothing changes.
	path := fmt.Sprintf("/api/programs/1/costs/%d", nextID)
	conflict(call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"start_date": "2026-12-15"}),
		"North from 2026-01-01 to 2026-12-31")
	resp = call(t, ts, client, dept, http.MethodGet, path, nil)
	require.Equal(t, costDate(t, "2027-01-01"), costView(t, resp).StartDate)

	// A record doesn't overlap itself.
	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"end_date": "2027-11-30", "total_amount_cents": 2000})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	require.Equal(t, costDate(t, "2027-11-30"), costView(t, resp).EndDate)
	require.Equal(t, int64(2000), costView(t, resp).TotalCents)

	// A deleted record is out of the way.
	require.NoError(t, srv.store.Delete(&models.ProgramCost{}, firstID).Error)
	resp = create(&north, "2026-06-01", "2026-06-30")
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
}

// An edit is made to the record as stored when the save starts: two edits of
// different fields both stay, and an edit that fails saves nothing.
func TestProgramCostEditsKeepEachOther(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)

	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": w.north.ID, "pricing_method": "per_seat", "start_date": "2026-01-01",
		"seats_purchased": 20, "price_per_seat_cents": 100,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	id := costView(t, resp).ID
	path := fmt.Sprintf("/api/programs/1/costs/%d", id)

	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"end_date": "2026-06-30"})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"price_per_seat_cents": 200})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	both := costView(t, call(t, ts, client, dept, http.MethodGet, path, nil))
	require.Equal(t, costDate(t, "2026-06-30"), both.EndDate, "the first edit stays")
	require.Equal(t, int64(200), *both.PricePerSeatCents)

	// The edit gets the stored record, and its error comes back as it is.
	refused := errors.New("refused")
	_, _, err := srv.store.UpdateProgramCost(1, id, func(cost *models.ProgramCost) error {
		require.Equal(t, costDate(t, "2026-06-30"), cost.EndDate.UTC())
		require.Equal(t, int64(200), *cost.PricePerSeatCents)
		seats := int64(1)
		cost.SeatsPurchased = &seats
		return refused
	})
	require.ErrorIs(t, err, refused)
	require.Equal(t, int64(20), *costView(t, call(t, ts, client, dept, http.MethodGet, path, nil)).SeatsPurchased,
		"nothing is saved when the edit fails")
}

// Bad records are refused with 400 and nothing is saved.
func TestProgramCostValidation(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)
	north := w.north.ID

	for _, tt := range []struct {
		name    string
		path    string
		body    map[string]any
		status  int
		message string
	}{
		{"no_method", "/api/programs/1/costs", map[string]any{"start_date": "2026-01-01"}, http.StatusBadRequest, "pricing_method is required"},
		{"unknown_method", "/api/programs/1/costs", map[string]any{"pricing_method": "monthly", "start_date": "2026-01-01"}, http.StatusBadRequest, "pricing_method must be"},
		{"no_start", "/api/programs/1/costs", map[string]any{"pricing_method": "bulk", "total_amount_cents": 1}, http.StatusBadRequest, "start_date is required"},
		{"bad_date", "/api/programs/1/costs", map[string]any{"pricing_method": "bulk", "start_date": "01/02/2026", "total_amount_cents": 1}, http.StatusBadRequest, "start_date must be a date"},
		{"end_before_start", "/api/programs/1/costs", map[string]any{"pricing_method": "bulk", "start_date": "2026-02-01", "end_date": "2026-01-31", "total_amount_cents": 1}, http.StatusBadRequest, "end_date can't be before start_date"},
		{"per_seat_without_price", "/api/programs/1/costs", map[string]any{"pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 5}, http.StatusBadRequest, "needs seats_purchased and price_per_seat_cents"},
		{"per_seat_with_total", "/api/programs/1/costs", map[string]any{"pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 5, "price_per_seat_cents": 1, "total_amount_cents": 5}, http.StatusBadRequest, "can't have total_amount_cents"},
		{"no_seats", "/api/programs/1/costs", map[string]any{"pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 0, "price_per_seat_cents": 1}, http.StatusBadRequest, "seats_purchased must be more than 0"},
		{"negative_price", "/api/programs/1/costs", map[string]any{"pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 1, "price_per_seat_cents": -1}, http.StatusBadRequest, "can't be negative"},
		{"bulk_with_seats", "/api/programs/1/costs", map[string]any{"pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 5, "seats_purchased": 5}, http.StatusBadRequest, "can't have seats_purchased"},
		{"bulk_without_total", "/api/programs/1/costs", map[string]any{"pricing_method": "bulk", "start_date": "2026-01-01"}, http.StatusBadRequest, "needs total_amount_cents"},
		{"facility_not_offering", "/api/programs/4/costs", map[string]any{"facility_id": north, "pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1}, http.StatusBadRequest, "doesn't offer this program"},
		{"no_program", "/api/programs/999/costs", map[string]any{"pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1}, http.StatusNotFound, "program not found"},
		{"bad_program_id", "/api/programs/abc/costs", map[string]any{"pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1}, http.StatusBadRequest, "invalid program ID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, dept, http.MethodPost, tt.path, tt.body)
			require.Equal(t, tt.status, resp.status, resp.body)
			require.Contains(t, message(t, resp), tt.message)
		})
	}
	var count int64
	require.NoError(t, srv.store.Model(&models.ProgramCost{}).Count(&count).Error)
	require.Zero(t, count, "nothing saved")

	// An archived program can still get a record for its past costs.
	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/3/costs", map[string]any{
		"facility_id": north, "pricing_method": "bulk", "start_date": "2025-01-01", "total_amount_cents": 1,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)

	// So can an inactive one that a facility still offers.
	require.NoError(t, srv.store.Exec(`UPDATE programs SET is_active = false WHERE id = 2`).Error)
	resp = call(t, ts, client, dept, http.MethodPost, "/api/programs/2/costs", map[string]any{
		"facility_id": north, "pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)

	// Edits: the facility can't change; a new pricing method clears the old
	// method's amounts.
	resp = call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": north, "pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 3, "price_per_seat_cents": 100,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	path := fmt.Sprintf("/api/programs/1/costs/%d", costView(t, resp).ID)

	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"facility_id": w.south.ID})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
	require.Contains(t, message(t, resp), "facility_id can't be changed")

	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"pricing_method": "bulk"})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
	require.Contains(t, message(t, resp), "needs total_amount_cents")

	resp = call(t, ts, client, dept, http.MethodPatch, path, map[string]any{"pricing_method": "bulk", "total_amount_cents": 900})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	changed := costView(t, resp)
	require.Equal(t, models.PricingBulk, changed.PricingMethod)
	require.Nil(t, changed.SeatsPurchased)
	require.Nil(t, changed.PricePerSeatCents)
	require.Equal(t, int64(900), changed.TotalCents)
	require.Equal(t, w.deptAdmin.ID, *changed.UpdateUserID)

	resp = call(t, ts, client, dept, http.MethodPatch, "/api/programs/1/costs/999", map[string]any{"total_amount_cents": 1})
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)
}

// A cost record's metrics are measured from its program's classes and their
// enrollments, read as dates in the facility's time zone. Every period here
// has ended, so the numbers don't depend on today.
//
// Program 1's North class runs from 2026-01-05 with 10 seats; jdoe, leaver
// and bulkleaver are enrolled from then, and mmajor until a completion at
// 2026-03-01 00:00 UTC, which is 2026-02-28 in Chicago. Its South class runs
// from 2026-01-06 with 8 seats, with southres enrolled.
func TestProgramCostMetrics(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)

	// Neither a cancelled class nor a deleted enrollment counts.
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, srv.store.Exec(`INSERT INTO program_class_cohorts (id, class_id, program_id, facility_id, capacity, description, start_dt, status, created_at, updated_at)
		VALUES (4, 1, 1, ?, 50, 'Cancelled cohort', ?, 'Cancelled', ?, ?)`, w.north.ID, costDate(t, "2026-01-01"), day, day).Error)
	require.NoError(t, srv.store.Exec(`INSERT INTO program_class_enrollments (cohort_id, class_id, user_id, enrollment_status, enrolled_at, created_at, updated_at, deleted_at)
		VALUES (4, 1, ?, 'Enrolled', ?, ?, ?, NULL), (1, 1, ?, 'Enrolled', ?, ?, ?, ?)`,
		w.newbie.ID, day, day, day, w.newbie.ID, day, day, day, day).Error)

	create := func(body map[string]any) uint {
		t.Helper()
		resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", body)
		require.Equal(t, http.StatusCreated, resp.status, resp.body)
		return costView(t, resp).ID
	}
	metrics := func(id uint) models.ProgramCostMetrics {
		t.Helper()
		resp := call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs/%d/metrics", id), nil)
		require.Equal(t, http.StatusOK, resp.status, resp.body)
		var body resource[models.ProgramCostMetrics]
		require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
		return body.Data
	}
	ptr := func(n int64) *int64 { return &n }

	// January at North: 4 residents from the 5th through the 31st.
	jan := metrics(create(map[string]any{"facility_id": w.north.ID, "pricing_method": "per_seat",
		"start_date": "2026-01-01", "end_date": "2026-01-31", "seats_purchased": 10, "price_per_seat_cents": 1000}))
	require.Equal(t, 31, jan.DaysInPeriod)
	require.Equal(t, 31, jan.DaysMeasured)
	require.Equal(t, costDate(t, "2026-01-31"), *jan.MeasuredThrough)
	require.Equal(t, int64(4*27), jan.SeatDaysUsed)
	require.Equal(t, int64(10*31), jan.SeatDaysAvailable)
	require.InDelta(t, 108.0/310*100, *jan.AverageUtilization, 1e-9)
	require.Equal(t, int64(10000), jan.CostToDateCents)
	require.Equal(t, ptr(6516), jan.UnusedSpendCents) // 10000 x 202/310
	require.Equal(t, 4, jan.Participants)
	require.Equal(t, ptr(2500), jan.CostPerParticipantCents)
	require.Zero(t, jan.Completions)
	require.Nil(t, jan.CostPerCompletionCents)
	require.Nil(t, jan.FacilityShares)

	// February and March at North: mmajor completes on Chicago's 28 February.
	febMar := metrics(create(map[string]any{"facility_id": w.north.ID, "pricing_method": "per_seat",
		"start_date": "2026-02-01", "end_date": "2026-03-31", "seats_purchased": 10, "price_per_seat_cents": 1000}))
	require.Equal(t, int64(3*59+28), febMar.SeatDaysUsed)
	require.Equal(t, int64(10*59), febMar.SeatDaysAvailable)
	require.Equal(t, 1, febMar.Completions)
	require.Equal(t, ptr(10000), febMar.CostPerCompletionCents)

	// Statewide in April: North uses 30 seat-days and South 10.
	april := metrics(create(map[string]any{"pricing_method": "bulk",
		"start_date": "2026-04-01", "end_date": "2026-04-10", "total_amount_cents": 1000}))
	require.Equal(t, int64(40), april.SeatDaysUsed)
	require.Equal(t, int64(10*10+8*10), april.SeatDaysAvailable)
	require.Equal(t, 4, april.Participants)
	require.Equal(t, []models.CostFacilityShare{
		{FacilityID: w.north.ID, FacilityName: "North", SeatDaysUsed: 30, ShareCents: ptr(750)},
		{FacilityID: w.south.ID, FacilityName: "South", SeatDaysUsed: 10, ShareCents: ptr(250)},
	}, april.FacilityShares)

	// North's class is completed on 5 May. Completing a class leaves its end
	// date, so the class's history says when it stopped running.
	require.NoError(t, srv.store.Exec(`UPDATE program_class_cohorts SET status = 'Completed' WHERE id = 1`).Error)
	require.NoError(t, srv.store.Exec(`INSERT INTO program_classes_history (parent_ref_id, table_name, before_update, after_update, created_at)
		VALUES (1, 'program_class_cohorts', '{"status":"Active"}', '{"status":"Completed"}', ?)`, time.Date(2026, 5, 5, 18, 0, 0, 0, time.UTC)).Error)
	may := metrics(create(map[string]any{"facility_id": w.north.ID, "pricing_method": "bulk",
		"start_date": "2026-05-01", "end_date": "2026-05-10", "total_amount_cents": 1000}))
	require.Equal(t, int64(3*5), may.SeatDaysUsed)
	require.Equal(t, int64(10*5), may.SeatDaysAvailable)

	// Another program's record isn't found under this one.
	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/2/costs", map[string]any{
		"pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	resp = call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs/%d/metrics", costView(t, resp).ID), nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)
	resp = call(t, ts, client, dept, http.MethodGet, "/api/programs/1/costs/999/metrics", nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)
}

// Only department and system admins may use the cost routes. Instructors are
// facility admins assigned to classes, so they and every other facility admin
// are refused, as are residents.
func TestProgramCostAccess(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)

	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": w.north.ID, "pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	cost := fmt.Sprintf("/api/programs/1/costs/%d", costView(t, resp).ID)

	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/programs/1/costs"},
		{http.MethodGet, cost},
		{http.MethodGet, cost + "/metrics"},
		{http.MethodPost, "/api/programs/1/costs"},
		{http.MethodPatch, cost},
	}
	body := map[string]any{"pricing_method": "bulk", "start_date": "2028-01-01", "total_amount_cents": 1}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			for name, c := range map[string]*identity.Claims{
				"instructor":           w.claims(w.instructor),
				"facility_admin":       w.claims(w.facAdmin),
				"other_facility_admin": w.claims(w.southAdmin),
			} {
				resp := call(t, ts, client, c, rt.method, rt.path, body)
				require.Equal(t, http.StatusUnauthorized, resp.status, "%s: %s", name, resp.body)
				require.Equal(t, "User is not allowed to view this resource\n", resp.body, name)
			}
			resp := call(t, ts, client, w.claims(w.resident), rt.method, rt.path, body)
			require.Equal(t, http.StatusUnauthorized, resp.status, resp.body)

			resp = call(t, ts, client, withFeatures(dept, features.ProgramManagement), rt.method, rt.path, body)
			require.Equal(t, http.StatusUnauthorized, resp.status, resp.body)
			require.Equal(t, "Feature not enabled", message(t, resp))
		})
	}
	var count int64
	require.NoError(t, srv.store.Model(&models.ProgramCost{}).Count(&count).Error)
	require.Equal(t, int64(1), count, "only the department admin's record was saved")
}

// Cost comes only from the cost routes: a program's own answers don't carry
// it, for an instructor or a department admin. Only the cost store reads
// program_costs, so the detailed list and the CSV export can't carry it
// either; their SQL is Postgres's, which the test database can't run.
func TestProgramCostNotInOtherAnswers(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	resp := call(t, ts, client, w.claims(w.deptAdmin), http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": w.north.ID, "pricing_method": "per_seat", "start_date": "2026-01-01", "seats_purchased": 7, "price_per_seat_cents": 4321,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)

	for _, c := range []*identity.Claims{w.claims(w.instructor), w.claims(w.deptAdmin)} {
		for _, path := range []string{"/api/programs", "/api/programs/1"} {
			resp := call(t, ts, client, c, http.MethodGet, path, nil)
			require.Equal(t, http.StatusOK, resp.status, "%s as %s: %s", path, c.Username, resp.body)
			lower := strings.ToLower(resp.body)
			for _, leak := range []string{"cost", "price", "seats_purchased", "pricing", "4321"} {
				require.NotContains(t, lower, leak, "%s as %s", path, c.Username)
			}
		}
	}
}

// The cost routes check the Program Costs screen, not Programs, and still
// pass only Admin location and system admins.
func TestProgramCostPermission(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)

	// as is c with these grants and the Programs and Program Costs screens'
	// permissions on.
	as := func(c *identity.Claims, grants map[permissions.Screen]permissions.Grant) *identity.Claims {
		c.Permissions = grants
		c.EnforcedScreens = []permissions.Screen{permissions.Programs, permissions.Costs}
		return c
	}
	all := permissions.Grant{Add: true, Edit: true, Delete: true}
	programsOnly := map[permissions.Screen]permissions.Grant{permissions.Programs: all}
	viewOnly := map[permissions.Screen]permissions.Grant{permissions.Costs: {}}
	canAdd := map[permissions.Screen]permissions.Grant{permissions.Costs: {Add: true}}
	canEdit := map[permissions.Screen]permissions.Grant{permissions.Costs: {Edit: true}}
	allCosts := map[permissions.Screen]permissions.Grant{permissions.Costs: all}

	tests := []struct {
		name   string
		claims *identity.Claims
		method string
		path   string
		action permissions.Action // what a denied request was refused
		status int
	}{
		{"Programs alone can't view costs", as(w.claims(w.deptAdmin), programsOnly), http.MethodGet, "/api/programs/1/costs", permissions.View, http.StatusForbidden},
		{"Programs alone can't view a cost", as(w.claims(w.deptAdmin), programsOnly), http.MethodGet, "/api/programs/1/costs/1", permissions.View, http.StatusForbidden},
		{"Programs alone can't view a cost's metrics", as(w.claims(w.deptAdmin), programsOnly), http.MethodGet, "/api/programs/1/costs/1/metrics", permissions.View, http.StatusForbidden},
		{"a view grant can view", as(w.claims(w.deptAdmin), viewOnly), http.MethodGet, "/api/programs/1/costs", "", http.StatusOK},
		{"a view grant can view a cost's metrics", as(w.claims(w.deptAdmin), viewOnly), http.MethodGet, "/api/programs/1/costs/1/metrics", "", http.StatusNotFound},
		{"a view grant can't add", as(w.claims(w.deptAdmin), viewOnly), http.MethodPost, "/api/programs/1/costs", permissions.Add, http.StatusForbidden},
		{"an add grant can't edit", as(w.claims(w.deptAdmin), canAdd), http.MethodPatch, "/api/programs/1/costs/1", permissions.Edit, http.StatusForbidden},
		{"an add grant can add", as(w.claims(w.deptAdmin), canAdd), http.MethodPost, "/api/programs/1/costs", "", http.StatusBadRequest},
		{"an edit grant can edit", as(w.claims(w.deptAdmin), canEdit), http.MethodPatch, "/api/programs/1/costs/1", "", http.StatusNotFound},
		{"a facility admin with the grant still can't", as(w.claims(w.facAdmin), allCosts), http.MethodGet, "/api/programs/1/costs", "", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := call(t, ts, client, tt.claims, tt.method, tt.path, map[string]any{})
			require.Equal(t, tt.status, resp.status, resp.body)
			if tt.action != "" {
				var body resource[permissionDenied]
				require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
				require.Equal(t, permissionDenied{Screen: permissions.Costs, Action: tt.action}, body.Data)
			}
		})
	}
}
