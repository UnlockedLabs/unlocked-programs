package models

import (
	"math"
	"math/bits"
	"sort"
	"time"
)

// Cost metrics: how much of what a cost record paid for was used, and what it
// produced. Use is counted in seat-days: one seat, used or available, for one
// day, so a class that ends partway through the period doesn't read as waste.

// CostClass is a class a cost record pays for: its facility, its capacity and
// the dates it runs. EndDate is nil for a class with no end date. CompletedAt
// is when the class was last marked Completed, nil if it isn't Completed:
// completing a class doesn't change its end date.
type CostClass struct {
	ID           uint
	FacilityID   uint
	FacilityName string
	Timezone     string
	Capacity     int64
	StartDate    time.Time
	EndDate      *time.Time
	CompletedAt  *time.Time
}

// lastDay is the last day the class runs, nil while it has no end: its end
// date, or the day it was completed in loc if that came first.
func (c CostClass) lastDay(loc *time.Location) *time.Time {
	var last *time.Time
	if c.EndDate != nil {
		d := DateOf(*c.EndDate)
		last = &d
	}
	if c.CompletedAt != nil {
		if d := DateIn(*c.CompletedAt, loc); last == nil || d.Before(*last) {
			last = &d
		}
	}
	return last
}

// CostEnrollment is an enrollment in one of those classes. EndedAt is nil
// while it is open.
type CostEnrollment struct {
	UserID     uint
	CohortID   uint
	Status     ProgramEnrollmentStatus
	EnrolledAt *time.Time
	EndedAt    *time.Time
}

// ProgramCostMetrics is what a cost record's money bought, measured from the
// start of its period through today, or through its last day once it has
// ended. A nil figure can't be worked out: the views show it as "--".
type ProgramCostMetrics struct {
	CostID       uint `json:"cost_id"`
	DaysInPeriod int  `json:"days_in_period"`
	// DaysMeasured is the days of the period up to and including today.
	DaysMeasured int `json:"days_measured"`
	// MeasuredThrough is the last day measured, nil before the period starts.
	MeasuredThrough   *time.Time `json:"measured_through"`
	SeatDaysUsed      int64      `json:"seat_days_used"`
	SeatDaysAvailable int64      `json:"seat_days_available"`
	// AverageUtilization is SeatDaysUsed / SeatDaysAvailable as a percentage,
	// capped at 100. It is nil when no seat-days were available.
	AverageUtilization *float64 `json:"average_utilization"`
	TotalCents         int64    `json:"total_cents"`
	// CostToDateCents is the total prorated to the days measured.
	CostToDateCents int64 `json:"cost_to_date_cents"`
	// UnusedSpendCents is the part of the cost to date that paid for unused
	// seat-days. It is nil when AverageUtilization is.
	UnusedSpendCents *int64 `json:"unused_spend_cents"`
	// Participants is the residents who used a seat in the period, each
	// counted once.
	Participants int `json:"participants"`
	// Completions is the residents who completed one of the classes on a day
	// of the period, each counted once.
	Completions             int    `json:"completions"`
	CostPerParticipantCents *int64 `json:"cost_per_participant_cents"`
	CostPerCompletionCents  *int64 `json:"cost_per_completion_cents"`
	// FacilityShares splits a statewide record's total between the facilities
	// with a class running on a day measured, by the seat-days used at each.
	// It is nil for a facility's own record.
	FacilityShares []CostFacilityShare `json:"facility_shares"`
}

// CostFacilityShare is one facility's part of a statewide record. ShareCents
// is nil when no seat was used at any facility.
type CostFacilityShare struct {
	FacilityID   uint   `json:"facility_id"`
	FacilityName string `json:"facility_name"`
	SeatDaysUsed int64  `json:"seat_days_used"`
	ShareCents   *int64 `json:"share_cents"`
}

// DateOf is the calendar date a date column holds.
func DateOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// DateIn is the calendar date in loc at the moment t.
func DateIn(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// CalculateCostMetrics measures cost against its classes and their
// enrollments, as of today's date.
//
// A seat is in use from the day a resident is enrolled through the day the
// enrollment closes, whatever the closing status, or through today while it
// is open. It counts only on days of the period when its class runs. Seats
// available each day are the seats purchased for a per-seat record, and the
// combined capacity of the classes running that day for a bulk record, so a
// bulk record's days with no class running count for nothing. Enrollment times
// are read as dates in the time zone of the class's facility.
func CalculateCostMetrics(cost ProgramCost, today time.Time, classes []CostClass, enrollments []CostEnrollment) ProgramCostMetrics {
	p := newCostPeriod(cost, today)
	m := ProgramCostMetrics{
		CostID:       cost.ID,
		DaysInPeriod: p.days,
		DaysMeasured: p.measured,
		TotalCents:   cost.TotalCents(),
	}
	if p.measured > 0 {
		last := p.start.AddDate(0, 0, p.measured-1)
		m.MeasuredThrough = &last
	}

	// The days measured each class runs, and the capacity running each day.
	type classDays struct {
		class  CostClass
		lo, hi int
	}
	byID := make(map[uint]classDays, len(classes))
	capacity := make([]int64, p.measured)
	locations := make(map[string]*time.Location)
	for _, c := range classes {
		lo, hi := p.clip(DateOf(c.StartDate), c.lastDay(location(locations, c.Timezone)))
		byID[c.ID] = classDays{class: c, lo: lo, hi: hi}
		for d := lo; d <= hi; d++ {
			capacity[d] += c.Capacity
		}
	}

	usedAt := make(map[uint]int64)
	participants := make(map[uint]bool)
	completed := make(map[uint]bool)
	for _, e := range enrollments {
		cd, ok := byID[e.CohortID]
		if !ok {
			continue
		}
		loc := location(locations, cd.class.Timezone)
		var end *time.Time
		if e.EndedAt != nil {
			d := DateIn(*e.EndedAt, loc)
			end = &d
			if e.Status == EnrollmentCompleted && p.inPeriod(d) {
				completed[e.UserID] = true
			}
		}
		if e.EnrolledAt == nil {
			continue
		}
		lo, hi := p.clip(DateIn(*e.EnrolledAt, loc), end)
		lo, hi = max(lo, cd.lo), min(hi, cd.hi)
		if lo > hi {
			continue
		}
		usedAt[cd.class.FacilityID] += int64(hi - lo + 1)
		participants[e.UserID] = true
	}

	for _, used := range usedAt {
		m.SeatDaysUsed += used
	}
	if cost.PricingMethod == PricingPerSeat && cost.SeatsPurchased != nil {
		m.SeatDaysAvailable = *cost.SeatsPurchased * int64(p.measured)
	} else {
		for _, c := range capacity {
			m.SeatDaysAvailable += c
		}
	}

	m.CostToDateCents = m.TotalCents
	if p.measured < p.days {
		m.CostToDateCents = roundCents(float64(m.TotalCents) * float64(p.measured) / float64(p.days))
	}
	if m.SeatDaysAvailable > 0 {
		used := math.Min(float64(m.SeatDaysUsed)/float64(m.SeatDaysAvailable), 1)
		percent := used * 100
		unused := roundCents(float64(m.CostToDateCents) * (1 - used))
		m.AverageUtilization, m.UnusedSpendCents = &percent, &unused
	}

	m.Participants, m.Completions = len(participants), len(completed)
	m.CostPerParticipantCents = perCents(m.TotalCents, m.Participants)
	m.CostPerCompletionCents = perCents(m.TotalCents, m.Completions)

	if cost.FacilityID == nil {
		// Each facility with a class running on a day measured, by name.
		var facilities []CostFacilityShare
		seen := make(map[uint]bool)
		for _, cd := range byID {
			if cd.lo > cd.hi || seen[cd.class.FacilityID] {
				continue
			}
			seen[cd.class.FacilityID] = true
			facilities = append(facilities, CostFacilityShare{
				FacilityID:   cd.class.FacilityID,
				FacilityName: cd.class.FacilityName,
				SeatDaysUsed: usedAt[cd.class.FacilityID],
			})
		}
		sort.Slice(facilities, func(i, j int) bool {
			if facilities[i].FacilityName != facilities[j].FacilityName {
				return facilities[i].FacilityName < facilities[j].FacilityName
			}
			return facilities[i].FacilityID < facilities[j].FacilityID
		})
		weights := make([]int64, len(facilities))
		for i, f := range facilities {
			weights[i] = f.SeatDaysUsed
		}
		for i, share := range splitCents(m.TotalCents, weights) {
			facilities[i].ShareCents = &share
		}
		m.FacilityShares = facilities
	}
	return m
}

// costPeriod is a cost record's days, counted from 0 on its start date.
type costPeriod struct {
	start time.Time
	// days is every day of the period, measured those up to and including
	// today.
	days, measured int
}

func newCostPeriod(cost ProgramCost, today time.Time) costPeriod {
	p := costPeriod{start: DateOf(cost.StartDate)}
	p.days = p.index(DateOf(cost.EndDate)) + 1
	p.measured = min(max(p.index(DateOf(today))+1, 0), p.days)
	return p
}

// index is date's day of the period: negative before it starts, days or more
// after it ends.
func (p costPeriod) index(date time.Time) int {
	return int(date.Sub(p.start).Hours() / 24)
}

func (p costPeriod) inPeriod(date time.Time) bool {
	d := p.index(date)
	return d >= 0 && d < p.days
}

// clip is the days measured from from through until (with no end when until is
// nil), as the first and last day. lo > hi when there are none.
func (p costPeriod) clip(from time.Time, until *time.Time) (lo, hi int) {
	lo, hi = max(p.index(from), 0), p.measured-1
	if until != nil {
		hi = min(hi, p.index(*until))
	}
	return lo, hi
}

// location is the time zone named tz, loaded once per name. A name that isn't
// a time zone is read as UTC.
func location(cache map[string]*time.Location, tz string) *time.Location {
	if loc, ok := cache[tz]; ok {
		return loc
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	cache[tz] = loc
	return loc
}

func roundCents(cents float64) int64 {
	return int64(math.Round(cents))
}

// perCents is total split n ways, nil when n is 0.
func perCents(total int64, n int) *int64 {
	if n == 0 {
		return nil
	}
	each := roundCents(float64(total) / float64(n))
	return &each
}

// splitCents splits total in proportion to weights, in whole cents that add up
// to total: each part is rounded down, then the cents left over go one each to
// the parts that lost the most in rounding. It is nil when the weights add up
// to 0. Neither total nor a weight is ever negative.
func splitCents(total int64, weights []int64) []int64 {
	var sum int64
	for _, w := range weights {
		sum += w
	}
	if sum == 0 {
		return nil
	}
	parts := make([]int64, len(weights))
	remainders := make([]int64, len(weights))
	left := total
	for i, w := range weights {
		// total*w can overflow an int64, so it is worked out in 128 bits. The
		// quotient fits: w <= sum, so it is at most total.
		hi, lo := bits.Mul64(uint64(total), uint64(w))
		q, r := bits.Div64(hi, lo, uint64(sum))
		parts[i], remainders[i] = int64(q), int64(r)
		left -= parts[i]
	}
	order := make([]int, len(weights))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return remainders[order[a]] > remainders[order[b]] })
	for i := int64(0); i < left; i++ {
		parts[order[i]]++
	}
	return parts
}
