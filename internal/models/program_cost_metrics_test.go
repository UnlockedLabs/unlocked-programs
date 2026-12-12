package models

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCalculateCostMetrics(t *testing.T) {
	date := func(s string) time.Time {
		d, err := time.Parse(CostDateFormat, s)
		require.NoError(t, err)
		return d
	}
	ptr := func(n int64) *int64 { return &n }
	north, south, east := uint(1), uint(2), uint(3)
	names := map[uint]string{north: "North", south: "South", east: "East"}
	perSeat := func(start, end string, seats, priceCents int64) ProgramCost {
		return ProgramCost{DatabaseFields: DatabaseFields{ID: 7}, ProgramID: 1, FacilityID: &north, PricingMethod: PricingPerSeat,
			StartDate: date(start), EndDate: date(end), SeatsPurchased: &seats, PricePerSeatCents: &priceCents}
	}
	bulk := func(facility *uint, start, end string, totalCents int64) ProgramCost {
		return ProgramCost{DatabaseFields: DatabaseFields{ID: 7}, ProgramID: 1, FacilityID: facility, PricingMethod: PricingBulk,
			StartDate: date(start), EndDate: date(end), TotalAmountCents: &totalCents}
	}
	// class runs from start through end ("" for no end date).
	class := func(id, facility uint, capacity int64, start, end string) CostClass {
		c := CostClass{ID: id, FacilityID: facility, FacilityName: names[facility], Timezone: "America/Chicago", Capacity: capacity, StartDate: date(start)}
		if end != "" {
			d := date(end)
			c.EndDate = &d
		}
		return c
	}
	// completed is class c marked Completed at noon on day, in the facility's
	// time.
	completed := func(c CostClass, day string) CostClass {
		c.CompletedAt = timePtr(date(day).Add(18 * time.Hour))
		return c
	}
	// enroll is user's enrollment in cohort from noon on from, closed with
	// status at noon on to ("" while it is open), in the facility's time.
	enroll := func(user, cohort uint, status ProgramEnrollmentStatus, from, to string) CostEnrollment {
		noon := func(s string) *time.Time {
			d := date(s).Add(18 * time.Hour) // noon in America/Chicago
			return &d
		}
		e := CostEnrollment{UserID: user, CohortID: cohort, Status: status, EnrolledAt: noon(from)}
		if to != "" {
			e.EndedAt = noon(to)
		}
		return e
	}
	// residents enrolls users first through first+n-1 in cohort from from.
	residents := func(first uint, n int, cohort uint, status ProgramEnrollmentStatus, from, to string) []CostEnrollment {
		var out []CostEnrollment
		for i := range n {
			out = append(out, enroll(first+uint(i), cohort, status, from, to))
		}
		return out
	}
	join := func(groups ...[]CostEnrollment) []CostEnrollment {
		var out []CostEnrollment
		for _, g := range groups {
			out = append(out, g...)
		}
		return out
	}

	type want struct {
		daysInPeriod, daysMeasured int
		measuredThrough            string // "" for none
		used, available            int64
		utilization                *float64 // percent
		costToDate                 int64
		unused                     *int64
		participants, completions  int
		perParticipant             *int64
		perCompletion              *int64
		shares                     []CostFacilityShare
	}
	percent := func(p float64) *float64 { return &p }

	for _, tt := range []struct {
		name        string
		cost        ProgramCost
		today       string
		classes     []CostClass
		enrollments []CostEnrollment
		want        want
	}{
		{
			// The ticket's worked example: $10,000 for 20 seats over 100
			// days, 50 days in, 10 residents using 500 seat-days, 4 of
			// whom completed.
			name:    "worked_example",
			cost:    perSeat("2026-01-01", "2026-04-10", 20, 50000),
			today:   "2026-02-19",
			classes: []CostClass{class(1, north, 20, "2026-01-01", "")},
			enrollments: join(
				residents(1, 6, 1, Enrolled, "2026-01-01", ""),
				residents(7, 4, 1, EnrollmentCompleted, "2026-01-01", "2026-02-19"),
			),
			want: want{daysInPeriod: 100, daysMeasured: 50, measuredThrough: "2026-02-19",
				used: 500, available: 1000, utilization: percent(50),
				costToDate: 500000, unused: ptr(250000),
				participants: 10, completions: 4, perParticipant: ptr(100000), perCompletion: ptr(250000)},
		},
		{
			// Class 1 runs the 1st to the 4th and class 2 the 6th to the
			// 10th; nothing runs on the 5th, so it counts for nothing.
			name:  "bulk_day_with_no_class_running",
			cost:  bulk(&north, "2026-03-01", "2026-03-10", 70000),
			today: "2026-12-01",
			classes: []CostClass{
				class(1, north, 5, "2026-03-01", "2026-03-04"),
				class(2, north, 10, "2026-03-06", "2026-03-10"),
			},
			enrollments: []CostEnrollment{
				enroll(1, 1, Enrolled, "2026-03-01", ""), // 4 days: the class ends on the 4th
				enroll(2, 2, Enrolled, "2026-03-05", ""), // 5 days: the class starts on the 6th
			},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-03-10",
				used: 9, available: 5*4 + 10*5, utilization: percent(9.0 / 70 * 100),
				costToDate: 70000, unused: ptr(61000),
				participants: 2, perParticipant: ptr(35000)},
		},
		{
			name:        "same_day_enroll_and_exit",
			cost:        perSeat("2026-01-01", "2026-01-10", 1, 1000),
			today:       "2026-12-01",
			classes:     []CostClass{class(1, north, 10, "2026-01-01", "")},
			enrollments: []CostEnrollment{enroll(1, 1, EnrollmentIncompleteWithdrawn, "2026-01-05", "2026-01-05")},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 1, available: 10, utilization: percent(10),
				costToDate: 1000, unused: ptr(900),
				participants: 1, perParticipant: ptr(1000)},
		},
		{
			// 3 days, then 5 more after re-enrolling: one participant.
			name:    "exit_and_re_enroll",
			cost:    perSeat("2026-01-01", "2026-01-10", 2, 1000),
			today:   "2026-12-01",
			classes: []CostClass{class(1, north, 10, "2026-01-01", "")},
			enrollments: []CostEnrollment{
				enroll(1, 1, EnrollmentIncompleteWithdrawn, "2026-01-01", "2026-01-03"),
				enroll(1, 1, Enrolled, "2026-01-06", ""),
			},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 8, available: 20, utilization: percent(40),
				costToDate: 2000, unused: ptr(1200),
				participants: 1, perParticipant: ptr(2000)},
		},
		{
			// 3 residents on 2 purchased seats.
			name:        "utilization_caps_at_100",
			cost:        perSeat("2026-01-01", "2026-01-10", 2, 1000),
			today:       "2026-12-01",
			classes:     []CostClass{class(1, north, 10, "2026-01-01", "")},
			enrollments: residents(1, 3, 1, Enrolled, "2026-01-01", ""),
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 30, available: 20, utilization: percent(100),
				costToDate: 2000, unused: ptr(0),
				participants: 3, perParticipant: ptr(667)},
		},
		{
			// North uses 30 seat-days and South 10, so North pays 3/4.
			// East runs a class nobody used, so its share is 0.
			name:  "statewide_split_across_facilities",
			cost:  bulk(nil, "2026-01-01", "2026-01-10", 1000),
			today: "2026-12-01",
			classes: []CostClass{
				class(1, north, 5, "2026-01-01", ""),
				class(2, south, 5, "2026-01-01", ""),
				class(3, east, 5, "2026-01-01", ""),
			},
			enrollments: join(
				residents(1, 3, 1, Enrolled, "2026-01-01", ""),
				residents(4, 1, 2, Enrolled, "2026-01-01", ""),
			),
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 40, available: 150, utilization: percent(40.0 / 150 * 100),
				costToDate: 1000, unused: ptr(733),
				participants: 4, perParticipant: ptr(250),
				shares: []CostFacilityShare{
					{FacilityID: east, FacilityName: "East", SeatDaysUsed: 0, ShareCents: ptr(0)},
					{FacilityID: north, FacilityName: "North", SeatDaysUsed: 30, ShareCents: ptr(750)},
					{FacilityID: south, FacilityName: "South", SeatDaysUsed: 10, ShareCents: ptr(250)},
				}},
		},
		{
			// A class that ended before the period has no share.
			name:  "statewide_with_no_seat_used",
			cost:  bulk(nil, "2026-01-01", "2026-01-10", 1000),
			today: "2026-12-01",
			classes: []CostClass{
				class(1, north, 5, "2026-01-01", ""),
				class(2, south, 5, "2025-01-01", "2025-12-31"),
			},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 0, available: 50, utilization: percent(0),
				costToDate: 1000, unused: ptr(1000),
				shares: []CostFacilityShare{{FacilityID: north, FacilityName: "North"}}},
		},
		{
			// Completing a class leaves its end date as scheduled: its seats
			// stop on the day it was completed. The class with no end date
			// was completed on the 3rd; the one scheduled to end on the 4th
			// was completed later, so it ends on the 4th.
			name:  "completed_classes_stop_on_the_day_completed",
			cost:  bulk(&north, "2026-03-01", "2026-03-10", 1000),
			today: "2026-12-01",
			classes: []CostClass{
				completed(class(1, north, 10, "2026-03-01", "2026-03-10"), "2026-03-05"),
				completed(class(2, north, 5, "2026-03-01", ""), "2026-03-03"),
				completed(class(3, north, 2, "2026-03-01", "2026-03-04"), "2026-03-08"),
			},
			enrollments: []CostEnrollment{enroll(1, 1, EnrollmentCompleted, "2026-03-01", "2026-03-05")},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-03-10",
				used: 5, available: 10*5 + 5*3 + 2*4, utilization: percent(5.0 / 73 * 100),
				costToDate: 1000, unused: ptr(932),
				participants: 1, completions: 1, perParticipant: ptr(1000), perCompletion: ptr(1000)},
		},
		{
			// A per-seat record pays for its seats every day, with a class
			// running or not.
			name:  "per_seat_with_no_class_running",
			cost:  perSeat("2026-01-01", "2026-01-10", 5, 200),
			today: "2026-12-01",
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 0, available: 50, utilization: percent(0),
				costToDate: 1000, unused: ptr(1000)},
		},
		{
			name:        "bulk_with_no_capacity",
			cost:        bulk(&north, "2026-01-01", "2026-01-10", 1000),
			today:       "2026-01-05",
			classes:     []CostClass{class(1, north, 0, "2026-01-01", "")},
			enrollments: []CostEnrollment{enroll(1, 1, Enrolled, "2026-01-01", "")},
			want: want{daysInPeriod: 10, daysMeasured: 5, measuredThrough: "2026-01-05",
				used: 5, available: 0, costToDate: 500,
				participants: 1, perParticipant: ptr(1000)},
		},
		{
			name:        "period_not_started",
			cost:        perSeat("2027-01-01", "2027-12-31", 10, 100),
			today:       "2026-12-01",
			classes:     []CostClass{class(1, north, 10, "2026-01-01", "")},
			enrollments: []CostEnrollment{enroll(1, 1, Enrolled, "2026-01-01", "")},
			want:        want{daysInPeriod: 365},
		},
		{
			// The first day of the period is the first day measured.
			name:        "first_day",
			cost:        perSeat("2026-01-01", "2026-01-10", 1, 1000),
			today:       "2026-01-01",
			classes:     []CostClass{class(1, north, 10, "2025-06-01", "")},
			enrollments: []CostEnrollment{enroll(1, 1, Enrolled, "2025-06-01", "")},
			want: want{daysInPeriod: 10, daysMeasured: 1, measuredThrough: "2026-01-01",
				used: 1, available: 1, utilization: percent(100),
				costToDate: 100, unused: ptr(0),
				participants: 1, perParticipant: ptr(1000)},
		},
		{
			// Completions count on a day of the period, once per resident,
			// and only Completed ones. Someone enrolled in a class that
			// hasn't started (no enrolled_at yet) used no seat.
			name:    "completions_in_the_period",
			cost:    perSeat("2026-01-01", "2026-01-10", 10, 100),
			today:   "2026-12-01",
			classes: []CostClass{class(1, north, 10, "2025-12-01", ""), class(2, north, 10, "2025-12-01", "")},
			enrollments: []CostEnrollment{
				enroll(1, 1, EnrollmentCompleted, "2025-12-01", "2025-12-31"), // the day before
				enroll(2, 1, EnrollmentCompleted, "2025-12-01", "2026-01-01"), // the first day
				enroll(3, 1, EnrollmentCompleted, "2025-12-01", "2026-01-10"), // the last day
				enroll(3, 2, EnrollmentCompleted, "2025-12-01", "2026-01-05"), // 3 again
				enroll(4, 1, EnrollmentCompleted, "2025-12-01", "2026-01-11"), // the day after
				enroll(5, 1, EnrollmentIncompleteDropped, "2025-12-01", "2026-01-05"),
				{UserID: 6, CohortID: 1, Status: Enrolled},
			},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 1 + 10 + 5 + 10 + 5, available: 100, utilization: percent(31),
				costToDate: 1000, unused: ptr(690),
				participants: 4, completions: 2, perParticipant: ptr(250), perCompletion: ptr(500)},
		},
		{
			// Enrolled at 9pm and closed at 8pm in Chicago, which is the
			// next day in UTC both times: the days are Chicago's.
			name:    "facility_time_zone",
			cost:    perSeat("2026-01-01", "2026-01-10", 1, 1000),
			today:   "2026-12-01",
			classes: []CostClass{class(1, north, 10, "2026-01-01", "")},
			enrollments: []CostEnrollment{{UserID: 1, CohortID: 1, Status: EnrollmentCompleted,
				EnrolledAt: timePtr(time.Date(2026, 1, 5, 3, 0, 0, 0, time.UTC)),
				EndedAt:    timePtr(time.Date(2026, 1, 11, 2, 0, 0, 0, time.UTC))}},
			want: want{daysInPeriod: 10, daysMeasured: 10, measuredThrough: "2026-01-10",
				used: 7, available: 10, utilization: percent(70),
				costToDate: 1000, unused: ptr(300),
				participants: 1, completions: 1, perParticipant: ptr(1000), perCompletion: ptr(1000)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateCostMetrics(tt.cost, date(tt.today), tt.classes, tt.enrollments)
			w := tt.want
			assert.Equal(t, uint(7), got.CostID)
			assert.Equal(t, w.daysInPeriod, got.DaysInPeriod, "days in period")
			assert.Equal(t, w.daysMeasured, got.DaysMeasured, "days measured")
			if w.measuredThrough == "" {
				assert.Nil(t, got.MeasuredThrough, "measured through")
			} else if assert.NotNil(t, got.MeasuredThrough, "measured through") {
				assert.Equal(t, date(w.measuredThrough), *got.MeasuredThrough, "measured through")
			}
			assert.Equal(t, w.used, got.SeatDaysUsed, "seat-days used")
			assert.Equal(t, w.available, got.SeatDaysAvailable, "seat-days available")
			if w.utilization == nil {
				assert.Nil(t, got.AverageUtilization, "utilization")
			} else if assert.NotNil(t, got.AverageUtilization, "utilization") {
				assert.InDelta(t, *w.utilization, *got.AverageUtilization, 1e-9, "utilization")
			}
			assert.Equal(t, tt.cost.TotalCents(), got.TotalCents, "total")
			assert.Equal(t, w.costToDate, got.CostToDateCents, "cost to date")
			assert.Equal(t, w.unused, got.UnusedSpendCents, "unused spend")
			assert.Equal(t, w.participants, got.Participants, "participants")
			assert.Equal(t, w.completions, got.Completions, "completions")
			assert.Equal(t, w.perParticipant, got.CostPerParticipantCents, "cost per participant")
			assert.Equal(t, w.perCompletion, got.CostPerCompletionCents, "cost per completion")
			assert.Equal(t, w.shares, got.FacilityShares, "facility shares")
		})
	}
}

func timePtr(t time.Time) *time.Time { return &t }

func TestSplitCents(t *testing.T) {
	for _, tt := range []struct {
		name    string
		total   int64
		weights []int64
		want    []int64
	}{
		{"even", 1000, []int64{30, 10}, []int64{750, 250}},
		{"leftover_cent_to_the_first_of_equals", 100, []int64{1, 1, 1}, []int64{34, 33, 33}},
		{"leftover_cent_to_the_biggest_remainder", 10, []int64{1, 2}, []int64{3, 7}},
		{"zero_weight_gets_nothing", 999, []int64{0, 1, 2}, []int64{0, 333, 666}},
		{"no_weights", 1000, []int64{0, 0}, nil},
		{"nothing_to_split", 0, []int64{1, 2}, []int64{0, 0}},
		// total*weight is past the int64 range in both of these.
		{"large_total", 10_000_000_000_000, []int64{1_000_000, 2_000_000}, []int64{3_333_333_333_333, 6_666_666_666_667}},
		{"largest_total", math.MaxInt64, []int64{1, 1}, []int64{4_611_686_018_427_387_904, 4_611_686_018_427_387_903}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, splitCents(tt.total, tt.weights))
		})
	}
}
