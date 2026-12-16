package handlers

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/features"
	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/permissions"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"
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

	// January at North: 4 residents from the 5th through the 31st. The class
	// starts on the 5th, so the 10 seats are available on 27 days.
	jan := metrics(create(map[string]any{"facility_id": w.north.ID, "pricing_method": "per_seat",
		"start_date": "2026-01-01", "end_date": "2026-01-31", "seats_purchased": 10, "price_per_seat_cents": 1000}))
	require.Equal(t, 31, jan.DaysInPeriod)
	require.Equal(t, 31, jan.DaysMeasured)
	require.Equal(t, costDate(t, "2026-01-31"), *jan.MeasuredThrough)
	require.Equal(t, 27, jan.ClassDays)
	require.Equal(t, int64(4*27), jan.SeatDaysUsed)
	require.Equal(t, int64(10*27), jan.SeatDaysAvailable)
	require.InDelta(t, 40, *jan.AverageUtilization, 1e-9)
	require.Equal(t, int64(10000), jan.CostToDateCents)
	require.Equal(t, ptr(6000), jan.UnusedSpendCents)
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
	require.Equal(t, ptr(778), april.UnusedSpendCents) // 1000 x 140/180
	require.Equal(t, []models.CostFacilityShare{
		{FacilityID: w.north.ID, FacilityName: "North", SeatDaysUsed: 30, Participants: 3,
			ShareCents: ptr(750), CostToDateShareCents: ptr(750), UnusedSpendShareCents: ptr(584)},
		{FacilityID: w.south.ID, FacilityName: "South", SeatDaysUsed: 10, Participants: 1,
			ShareCents: ptr(250), CostToDateShareCents: ptr(250), UnusedSpendShareCents: ptr(194)},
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

// A class cancelled after the cost metrics read the classes, and before they
// read the enrollments, still counts the enrollments it had, as it is counted
// with its capacity. Program 1's North class has 4 residents in January.
func TestProgramCostClassCancelledWhileMeasured(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)

	resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", map[string]any{"facility_id": w.north.ID, "pricing_method": "per_seat",
		"start_date": "2026-01-01", "end_date": "2026-01-31", "seats_purchased": 10, "price_per_seat_cents": 1000})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	id := costView(t, resp).ID

	// Cancel the class once the classes are read: just before the next query,
	// of the classes' history. Scan runs as a row query, on the server's
	// goroutine.
	var cancelled atomic.Bool
	require.NoError(t, srv.store.Callback().Row().Before("gorm:row").Register("test:cancel_class", func(db *gorm.DB) {
		history := db.Statement.TableExpr != nil && strings.HasPrefix(db.Statement.TableExpr.SQL, "program_classes_history")
		if !history || cancelled.Swap(true) {
			return
		}
		if err := srv.store.Exec(`UPDATE program_class_cohorts SET status = 'Cancelled' WHERE id = 1`).Error; err != nil {
			t.Error(err)
		}
	}))

	resp = call(t, ts, client, dept, http.MethodGet, fmt.Sprintf("/api/programs/1/costs/%d/metrics", id), nil)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	require.True(t, cancelled.Load(), "the class was cancelled while measuring")
	var body resource[models.ProgramCostMetrics]
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	require.Equal(t, int64(4*27), body.Data.SeatDaysUsed)
	require.Equal(t, 4, body.Data.Participants)
}

// costAnswer is a cost route's answer of type T.
func costAnswer[T any](t *testing.T, resp routeResponse) T {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	var body resource[T]
	require.NoError(t, json.Unmarshal([]byte(resp.body), &body), resp.body)
	return body.Data
}

// A program's cost view shows the records of its current period, or else of
// the one that ended last, or else of the next, and every facility that
// offers the program, with or without a record. A facility's view shows its
// own records and its share of a statewide one. Adult Literacy is offered at
// North and South.
func TestProgramCostSummary(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)
	north, south := w.north.ID, w.south.ID

	create := func(body map[string]any) uint {
		t.Helper()
		resp := call(t, ts, client, dept, http.MethodPost, "/api/programs/1/costs", body)
		require.Equal(t, http.StatusCreated, resp.status, resp.body)
		return costView(t, resp).ID
	}
	summary := func(query string) models.ProgramCostSummary {
		t.Helper()
		return costAnswer[models.ProgramCostSummary](t, call(t, ts, client, dept, http.MethodGet, "/api/programs/1/costs/summary"+query, nil))
	}
	// costIDs is each facility's record, 0 for none.
	costIDs := func(s models.ProgramCostSummary) map[string]uint {
		t.Helper()
		ids := make(map[string]uint)
		for _, f := range s.Facilities {
			require.Equal(t, f.CostID == nil, f.Figures == nil, f.FacilityName)
			if f.CostID != nil {
				ids[f.FacilityName] = *f.CostID
			} else {
				ids[f.FacilityName] = 0
			}
		}
		return ids
	}

	s := summary("")
	require.Nil(t, s.Period)
	require.Empty(t, s.Records)
	require.Nil(t, s.Totals)
	require.Equal(t, []models.CostFacilityFigures{{FacilityID: north, FacilityName: "North"}, {FacilityID: south, FacilityName: "South"}}, s.Facilities)
	require.Zero(t, s.FacilitiesWithCosts)

	// Only a record for next year: it hasn't started, so nothing is measured.
	next := create(map[string]any{"facility_id": north, "pricing_method": "per_seat",
		"start_date": "2099-01-01", "end_date": "2099-12-31", "seats_purchased": 10, "price_per_seat_cents": 1000})
	s = summary("")
	require.Equal(t, models.CostPeriodUpcoming, *s.Period)
	require.Len(t, s.Records, 1)
	require.Equal(t, next, s.Records[0].ID)
	require.Equal(t, int64(10000), s.Totals.TotalCents)
	require.Zero(t, s.Totals.CostToDateCents)
	require.Equal(t, 1, s.Totals.Unmeasured)
	require.Nil(t, s.Totals.AverageUtilization)
	require.Equal(t, map[string]uint{"North": next, "South": 0}, costIDs(s))
	require.Equal(t, 1, s.FacilitiesWithCosts)

	// A statewide record that ended in April comes before next year's. North
	// used 30 of its 180 seat-days and South 10.
	april := create(map[string]any{"pricing_method": "bulk",
		"start_date": "2026-04-01", "end_date": "2026-04-10", "total_amount_cents": 1000})
	s = summary("")
	require.Equal(t, models.CostPeriodEnded, *s.Period)
	require.Equal(t, costDate(t, "2099-01-01"), *s.NextStartDate, "next year's record")
	require.Len(t, s.Records, 1)
	require.Equal(t, april, s.Records[0].ID)
	require.Equal(t, int64(40), s.Records[0].Metrics.SeatDaysUsed)
	require.Equal(t, int64(1000), s.Totals.TotalCents)
	require.InDelta(t, 40.0/180*100, *s.Totals.AverageUtilization, 1e-9)
	require.Equal(t, map[string]uint{"North": april, "South": april}, costIDs(s))
	require.Equal(t, 2, s.FacilitiesWithCosts)
	require.Equal(t, int64(750), s.Facilities[0].Figures.TotalCents)
	require.Equal(t, 3, s.Facilities[0].Figures.Participants)
	require.Equal(t, int64(250), s.Facilities[1].Figures.TotalCents)
	require.Equal(t, 1, s.Facilities[1].Figures.Participants)

	// South's view: its share, with the record's utilization.
	s = summary(fmt.Sprintf("?facility_id=%d", south))
	require.Equal(t, models.CostPeriodEnded, *s.Period)
	require.Nil(t, s.NextStartDate, "next year's record is North's")
	require.Len(t, s.Records, 1)
	require.Equal(t, int64(250), s.Records[0].Figures.TotalCents)
	require.Equal(t, int64(1000), s.Records[0].TotalCents, "the record itself is whole")
	require.Equal(t, int64(250), s.Totals.TotalCents)
	require.InDelta(t, 40.0/180*100, *s.Totals.AverageUtilization, 1e-9)
	require.Equal(t, map[string]uint{"South": april}, costIDs(s))

	// A current record at North comes before both. South has none, so its
	// view still shows April's.
	current := create(map[string]any{"facility_id": north, "pricing_method": "bulk",
		"start_date": "2026-05-01", "end_date": "2098-12-31", "total_amount_cents": 5000})
	s = summary("")
	require.Equal(t, models.CostPeriodCurrent, *s.Period)
	require.Len(t, s.Records, 1)
	require.Equal(t, current, s.Records[0].ID)
	require.Equal(t, int64(5000), s.Totals.TotalCents)
	require.Equal(t, map[string]uint{"North": current, "South": 0}, costIDs(s))
	require.Equal(t, 1, s.FacilitiesWithCosts)
	s = summary(fmt.Sprintf("?facility_id=%d", north))
	require.Equal(t, current, s.Records[0].ID)
	s = summary(fmt.Sprintf("?facility_id=%d", south))
	require.Equal(t, models.CostPeriodEnded, *s.Period)
	require.Equal(t, april, s.Records[0].ID)

	// A facility that stops offering the program leaves the view.
	require.NoError(t, srv.store.Exec(`UPDATE facilities_programs SET deleted_at = ? WHERE program_id = 1 AND facility_id = ?`, time.Now(), south).Error)
	require.Equal(t, map[string]uint{"North": current}, costIDs(summary("")))

	resp := call(t, ts, client, dept, http.MethodGet, "/api/programs/999/costs/summary", nil)
	require.Equal(t, http.StatusNotFound, resp.status, resp.body)
	for _, bad := range []string{"north", "0"} {
		resp = call(t, ts, client, dept, http.MethodGet, "/api/programs/1/costs/summary?facility_id="+bad, nil)
		require.Equal(t, http.StatusBadRequest, resp.status, bad)
	}
}

// Insights compares programs over their current cost periods. Programs with
// no current record are listed apart. At one facility, a statewide record
// counts as that facility's share, but doesn't list a program the facility
// doesn't offer. Old Program is archived and offered at North, and Welding
// is offered at North only.
func TestProgramCostComparison(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)
	north, south := w.north.ID, w.south.ID

	create := func(program uint, body map[string]any) {
		t.Helper()
		resp := call(t, ts, client, dept, http.MethodPost, fmt.Sprintf("/api/programs/%d/costs", program), body)
		require.Equal(t, http.StatusCreated, resp.status, resp.body)
	}
	compare := func(query string) models.ProgramCostComparison {
		t.Helper()
		return costAnswer[models.ProgramCostComparison](t, call(t, ts, client, dept, http.MethodGet, "/api/programs/cost-comparison"+query, nil))
	}
	names := func(c models.ProgramCostComparison) (compared, without []string) {
		for _, p := range c.Programs {
			compared = append(compared, p.ProgramName)
		}
		for _, p := range c.WithoutCost {
			without = append(without, p.ProgramName)
		}
		return compared, without
	}

	c := compare("")
	compared, without := names(c)
	require.Empty(t, compared)
	require.Equal(t, []string{"Adult Literacy", "South Only", "Welding"}, without, "not the archived program")
	require.Empty(t, c.FundingTypes)
	require.Zero(t, c.Totals.Records)

	create(1, map[string]any{"facility_id": north, "pricing_method": "per_seat",
		"start_date": "2026-01-01", "end_date": "2099-12-31", "seats_purchased": 10, "price_per_seat_cents": 1000})
	create(2, map[string]any{"pricing_method": "bulk", "start_date": "2026-01-01", "end_date": "2099-12-31", "total_amount_cents": 5000})
	create(3, map[string]any{"facility_id": north, "pricing_method": "bulk",
		"start_date": "2026-01-01", "end_date": "2099-12-31", "total_amount_cents": 300})
	create(4, map[string]any{"facility_id": south, "pricing_method": "bulk",
		"start_date": "2026-01-01", "end_date": "2026-01-31", "total_amount_cents": 100})

	// South Only's record has ended, and an archived program with a current
	// record is compared.
	c = compare("")
	compared, without = names(c)
	require.Equal(t, []string{"Adult Literacy", "Old Program", "Welding"}, compared)
	require.Equal(t, []string{"South Only"}, without)
	require.Equal(t, []models.PricingMethod{models.PricingPerSeat}, c.Programs[0].PricingMethods)
	require.False(t, c.Programs[0].Statewide)
	require.Equal(t, int64(10000), c.Programs[0].Figures.TotalCents)
	require.Equal(t, models.FederalGrants, c.Programs[0].FundingType)
	require.True(t, c.Programs[2].Statewide)
	require.Equal(t, int64(5000), c.Programs[2].Figures.TotalCents)
	require.Equal(t, 1, c.Programs[2].Figures.Unmeasured, "Welding's class hasn't started")
	require.Equal(t, int64(15300), c.Totals.TotalCents)
	require.Equal(t, 3, c.Totals.Records)
	require.Len(t, c.FundingTypes, 3)
	for i, ft := range []models.FundingType{models.FederalGrants, models.Other, models.StateGrants} {
		require.Equal(t, ft, c.FundingTypes[i].FundingType)
		require.Equal(t, 1, c.FundingTypes[i].Programs)
	}

	// At North, Welding's statewide record can't be split yet: no seat has
	// been used.
	c = compare(fmt.Sprintf("?facility_id=%d", north))
	compared, without = names(c)
	require.Equal(t, []string{"Adult Literacy", "Old Program", "Welding"}, compared)
	require.Empty(t, without)
	require.Equal(t, 1, c.Programs[2].Figures.Unsplit)
	require.Zero(t, c.Programs[2].Figures.TotalCents)
	require.Equal(t, int64(10300), c.Totals.TotalCents)

	// South has no current record, and doesn't offer Welding.
	c = compare(fmt.Sprintf("?facility_id=%d", south))
	compared, without = names(c)
	require.Empty(t, compared)
	require.Equal(t, []string{"Adult Literacy", "South Only"}, without)
	require.Zero(t, c.Totals.TotalCents)

	resp := call(t, ts, client, dept, http.MethodGet, "/api/programs/cost-comparison?facility_id=-1", nil)
	require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
}

// Only admins who see every facility may use the cost routes. Instructors are
// facility admins assigned to classes, so they and every other institution
// admin are refused, as are residents.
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
		{http.MethodGet, "/api/programs/1/costs/summary"},
		{http.MethodGet, "/api/programs/cost-comparison"},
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

// An admin at Central Office has the facility admin role but sees every
// facility, so they use every cost route as a department admin does.
func TestProgramCostCentralOffice(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	_, office := newOfficeAdmin(t, srv, w)

	resp := call(t, ts, client, office, http.MethodPost, "/api/programs/1/costs", map[string]any{
		"facility_id": w.north.ID, "pricing_method": "bulk", "start_date": "2026-01-01", "total_amount_cents": 1,
	})
	require.Equal(t, http.StatusCreated, resp.status, resp.body)
	cost := fmt.Sprintf("/api/programs/1/costs/%d", costView(t, resp).ID)

	for _, path := range []string{"/api/programs/1/costs", cost, cost + "/metrics", "/api/programs/1/costs/summary", "/api/programs/cost-comparison"} {
		resp := call(t, ts, client, office, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, resp.status, "%s: %s", path, resp.body)
	}
	resp = call(t, ts, client, office, http.MethodPatch, cost, map[string]any{"total_amount_cents": 2})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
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
		{"Programs alone can't view the cost summary", as(w.claims(w.deptAdmin), programsOnly), http.MethodGet, "/api/programs/1/costs/summary", permissions.View, http.StatusForbidden},
		{"Programs alone can't view the cost comparison", as(w.claims(w.deptAdmin), programsOnly), http.MethodGet, "/api/programs/cost-comparison", permissions.View, http.StatusForbidden},
		{"a view grant can view a cost's metrics", as(w.claims(w.deptAdmin), viewOnly), http.MethodGet, "/api/programs/1/costs/1/metrics", "", http.StatusNotFound},
		{"a view grant can view the cost summary", as(w.claims(w.deptAdmin), viewOnly), http.MethodGet, "/api/programs/1/costs/summary", "", http.StatusOK},
		{"a view grant can view the cost comparison", as(w.claims(w.deptAdmin), viewOnly), http.MethodGet, "/api/programs/cost-comparison", "", http.StatusOK},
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

// The Program Costs export has every record of every period: a statewide
// record as each facility's share, as the views show it, and the programs a
// facility offers with no record listed apart. Old Program is archived, so it
// isn't missing one.
func TestProgramCostsExport(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	dept := w.claims(w.deptAdmin)
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	today := func() string { return models.DateIn(time.Now(), chicago).Format(models.CostDateFormat) }

	for _, c := range []struct {
		program uint
		body    map[string]any
	}{
		// North used 30 of its 180 seat-days and South 10.
		{1, map[string]any{"pricing_method": "bulk", "start_date": "2026-04-01", "end_date": "2026-04-10", "total_amount_cents": 1000}},
		{2, map[string]any{"facility_id": w.north.ID, "pricing_method": "per_seat",
			"start_date": "2099-01-01", "end_date": "2099-12-31", "seats_purchased": 10, "price_per_seat_cents": 1000}},
	} {
		resp := call(t, ts, client, dept, http.MethodPost, fmt.Sprintf("/api/programs/%d/costs", c.program), c.body)
		require.Equal(t, http.StatusCreated, resp.status, resp.body)
	}
	export := func(c *identity.Claims, body map[string]any) routeResponse {
		t.Helper()
		body["type"], body["start_date"], body["end_date"] = "program_costs", "2000-01-01T00:00:00Z", "2026-12-31T23:59:59Z"
		if body["format"] == nil {
			body["format"] = "csv"
		}
		return call(t, ts, client, c, http.MethodPost, "/api/reports/generate", body)
	}
	csvRows := func(resp routeResponse) [][]string {
		t.Helper()
		require.Equal(t, http.StatusOK, resp.status, resp.body)
		r := csv.NewReader(strings.NewReader(resp.body))
		r.FieldsPerRecord = -1
		rows, err := r.ReadAll()
		require.NoError(t, err)
		return rows
	}

	before := today()
	rows := csvRows(export(dept, map[string]any{}))
	after := today()
	require.Equal(t, []string{"Program Name", "Program Type", "Funding Type", "Facility", "Pricing Method", "Period Start", "Period End",
		"Total Cost", "Cost to Date", "Avg Utilization (Period)", "Unused Spend", "Participants Served", "Completions",
		"Cost per Participant Served", "Cost per Completion", "As Of"}, rows[0])
	// The export reads the date itself, so a run crossing midnight in Chicago
	// has either day.
	asOf := rows[1][15]
	require.Contains(t, []string{before, after}, asOf)
	require.Equal(t, [][]string{
		{"Adult Literacy", "Educational", "Federal Grants", "North (statewide share)", "Bulk", "2026-04-01", "2026-04-10",
			"$8", "$8", "22%", "$6", "3", "0", "$3", "", asOf},
		{"Adult Literacy", "Educational", "Federal Grants", "South (statewide share)", "Bulk", "2026-04-01", "2026-04-10",
			"$3", "$3", "22%", "$2", "1", "0", "$3", "", asOf},
		{"Welding", "Vocational", "State Grants", "North", "Per seat", "2099-01-01", "2099-12-31",
			"$100", "$0", "", "", "0", "0", "", "", asOf},
	}, rows[1:4])
	require.Equal(t, [][]string{
		{"Programs without a cost record"},
		{"Program Name", "Program Type", "Funding Type", "Facility", "Note"},
		{"South Only", "Life Skills", "Other", "South", "No cost record"},
	}, rows[4:7])
	require.Equal(t, []string{"Notes"}, rows[7])
	require.Len(t, rows, 8+len(programCostNotes))

	// Columns come in the export's order, whatever order they're asked for in.
	rows = csvRows(export(dept, map[string]any{"columns": []string{"total_cost", "program_name", "facility"}}))
	require.Equal(t, [][]string{
		{"Program Name", "Facility", "Total Cost"},
		{"Adult Literacy", "North (statewide share)", "$8"},
		{"Adult Literacy", "South (statewide share)", "$3"},
		{"Welding", "North", "$100"},
	}, rows[:4])

	// At South: its share, and its program without a record.
	rows = csvRows(export(dept, map[string]any{"facility_ids": []uint{w.south.ID}, "columns": []string{"program_name", "facility", "total_cost"}}))
	require.Equal(t, [][]string{
		{"Program Name", "Facility", "Total Cost"},
		{"Adult Literacy", "South (statewide share)", "$3"},
	}, rows[:2])
	require.Equal(t, []string{"South Only", "Life Skills", "Other", "South", "No cost record"}, rows[4])

	// Filtered by program type: Welding is Vocational.
	rows = csvRows(export(dept, map[string]any{"program_types": []string{"Vocational"}, "columns": []string{"program_name"}}))
	require.Equal(t, [][]string{{"Program Name"}, {"Welding"}, {"Notes"}}, rows[:3])

	resp := export(dept, map[string]any{"columns": []string{"program_name", "nope"}})
	require.Equal(t, http.StatusBadRequest, resp.status, resp.body)
	require.Equal(t, `unknown column "nope"`, message(t, resp))

	// Excel stores the money and percentages as numbers, formatted to read
	// like the CSV.
	resp = export(dept, map[string]any{"format": "excel"})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	f, err := excelize.OpenReader(strings.NewReader(resp.body))
	require.NoError(t, err)
	shown, err := f.GetCellValue("Program Costs", "H2")
	require.NoError(t, err)
	require.Equal(t, "$8", shown)
	raw, err := f.GetCellValue("Program Costs", "H2", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	require.Equal(t, "7.5", raw)
	shown, err = f.GetCellValue("Program Costs", "J2")
	require.NoError(t, err)
	require.Equal(t, "22%", shown)
	blank, err := f.GetCellValue("Program Costs", "J4")
	require.NoError(t, err)
	require.Empty(t, blank, "Welding's utilization can't be measured yet")
	gap, err := f.GetCellValue("Program Costs", "A6")
	require.NoError(t, err)
	require.Equal(t, "Programs without a cost record", gap)

	// The PDF template gets every column and the ones to show.
	reports := &fakeReports{}
	srv.reports = reports
	resp = export(dept, map[string]any{"format": "pdf", "columns": []string{"program_name", "total_cost"}})
	require.Equal(t, http.StatusOK, resp.status, resp.body)
	require.Equal(t, "program_costs_report", reports.template)
	require.Equal(t, "Program Costs", reports.report.Title)
	require.Equal(t, map[string]string{"Columns": "|program_name|total_cost|", "Notes": strings.Join(programCostNotes, "\n\n")}, reports.report.Params)
	require.Len(t, reports.report.Rows, 3)
	require.Len(t, reports.report.Rows[0], len(programCostColumns))
	require.Equal(t, [][]string{{"South Only", "Life Skills", "Other", "South", "No cost record"}}, reports.report.SubRows)
	require.Equal(t, []reportFilter{
		{Label: "Facilities", Value: "All"},
		{Label: "Programs", Value: "All"},
		{Label: "Program Types", Value: "All"},
	}, reports.report.Filters)
}

// Only admins who see every facility, with the Program Costs screen, may
// export costs, as with the cost routes. Programs alone isn't enough.
func TestProgramCostsExportAccess(t *testing.T) {
	ts, client, srv, lms := newRouteTest(t)
	w := seedPrograms(t, srv.store, lms)
	body := map[string]any{"type": "program_costs", "format": "csv", "start_date": "2000-01-01T00:00:00Z", "end_date": "2026-12-31T23:59:59Z"}

	for _, u := range []*models.User{w.facAdmin, w.instructor, w.southAdmin} {
		resp := call(t, ts, client, w.claims(u), http.MethodPost, "/api/reports/generate", body)
		require.Equal(t, http.StatusForbidden, resp.status, "%s: %s", u.Username, resp.body)
		require.Equal(t, "program costs exports require DepartmentAdmin or SystemAdmin role", message(t, resp))
	}

	dept := w.claims(w.deptAdmin)
	dept.EnforcedScreens = []permissions.Screen{permissions.Programs, permissions.Costs}
	dept.Permissions = map[permissions.Screen]permissions.Grant{permissions.Programs: {Add: true, Edit: true, Delete: true}}
	resp := call(t, ts, client, dept, http.MethodPost, "/api/reports/generate", body)
	require.Equal(t, http.StatusForbidden, resp.status, resp.body)
	require.Contains(t, resp.body, `"screen":"program_costs"`)

	dept.Permissions = map[permissions.Screen]permissions.Grant{permissions.Costs: {}}
	resp = call(t, ts, client, dept, http.MethodPost, "/api/reports/generate", body)
	require.Equal(t, http.StatusOK, resp.status, resp.body)

	// An admin at Central Office exports costs as a department admin does.
	_, office := newOfficeAdmin(t, srv, w)
	resp = call(t, ts, client, office, http.MethodPost, "/api/reports/generate", body)
	require.Equal(t, http.StatusOK, resp.status, resp.body)
}

// Excel gets the whole percentage the CSV and PDF show, even one a hair under
// a half, which Excel would otherwise round up: 23 of 40 seat-days.
func TestProgramCostPercentCell(t *testing.T) {
	p := float64(23) / float64(40) * 100
	require.Less(t, p, 57.5)
	require.Equal(t, costCell{kind: costPercent, text: "57%", value: 0.57}, percentCell(&p))
	require.Equal(t, costCell{kind: costPercent}, percentCell(nil))
}
