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

// CostClass is a class a cost record pays for: its program and facility, its
// capacity and the dates it runs. EndDate is nil for a class with no end date.
// CompletedAt is when the class was last marked Completed, nil if it isn't
// Completed: completing a class doesn't change its end date.
type CostClass struct {
	ID           uint
	ProgramID    uint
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
	MeasuredThrough *time.Time `json:"measured_through"`
	// ClassDays is the days measured with one of the classes running. Seats
	// are available only on those days, so with none there is no use to
	// measure.
	ClassDays         int   `json:"class_days"`
	SeatDaysUsed      int64 `json:"seat_days_used"`
	SeatDaysAvailable int64 `json:"seat_days_available"`
	// AverageUtilization is SeatDaysUsed / SeatDaysAvailable as a percentage,
	// capped at 100. It is nil when no seat-days were available, or when
	// capacity is missing (see MissingCapacity).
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
	// ActiveResidents is the residents using a seat today: enrolled, not yet
	// closed, in a class running today. It is 0 when today isn't a day of the
	// period.
	ActiveResidents int `json:"active_residents"`
	// MissingCapacity is, for a bulk record, each facility with classes
	// running in the days measured that have no capacity. A bulk record's
	// seats are its classes' capacity, so while any is missing, utilization
	// and unused spend can't be worked out. It is nil when none is missing.
	MissingCapacity []CostMissingCapacity `json:"missing_capacity"`
	// Months is each calendar month of the days measured, oldest first, nil
	// before the period starts.
	Months []CostMonth `json:"months"`
	// FacilityShares splits a statewide record between the facilities with a
	// class running on a day measured, by the seat-days used at each, and
	// lists with a 0 share those where a resident completed in the period after
	// the classes stopped. It is nil for a facility's own record.
	FacilityShares []CostFacilityShare `json:"facility_shares"`
}

// CostMissingCapacity is how many of a facility's classes have no capacity.
type CostMissingCapacity struct {
	FacilityID   uint   `json:"facility_id"`
	FacilityName string `json:"facility_name"`
	Classes      int    `json:"classes"`
}

// CostMonth is one calendar month of a record's days measured. Month is
// YYYY-MM. AverageUtilization is the month's, worked out like the record's,
// and nil when the record's is or the month had no seat-days available.
type CostMonth struct {
	Month              string   `json:"month"`
	SeatDaysUsed       int64    `json:"seat_days_used"`
	SeatDaysAvailable  int64    `json:"seat_days_available"`
	AverageUtilization *float64 `json:"average_utilization"`
}

// CostFacilityShare is one facility's part of a statewide record: the seat-days
// used there, its residents counted as the record's are, and the record's
// total, cost to date and unused spend split by seat-days used. The money is
// nil when no seat was used at any facility, and UnusedSpendShareCents also
// when the record's unused spend is.
type CostFacilityShare struct {
	FacilityID            uint   `json:"facility_id"`
	FacilityName          string `json:"facility_name"`
	SeatDaysUsed          int64  `json:"seat_days_used"`
	Participants          int    `json:"participants"`
	Completions           int    `json:"completions"`
	ShareCents            *int64 `json:"share_cents"`
	CostToDateShareCents  *int64 `json:"cost_to_date_share_cents"`
	UnusedSpendShareCents *int64 `json:"unused_spend_share_cents"`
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
// are available only on days a class runs: the seats purchased for a per-seat
// record, and the combined capacity of the classes running that day for a
// bulk record. Days with no class running count for nothing, so a record with
// none has no utilization. Enrollment times are read as dates in the time
// zone of the class's facility.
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
	perSeat := cost.PricingMethod == PricingPerSeat && cost.SeatsPurchased != nil

	// The days measured each class runs, and how many classes run each day
	// and their combined capacity.
	type classDays struct {
		class  CostClass
		lo, hi int
	}
	byID := make(map[uint]classDays, len(classes))
	running := make([]int, p.measured)
	capacity := make([]int64, p.measured)
	missing := make(map[uint]*CostMissingCapacity)
	locations := make(map[string]*time.Location)
	for _, c := range classes {
		lo, hi := p.clip(DateOf(c.StartDate), c.lastDay(location(locations, c.Timezone)))
		byID[c.ID] = classDays{class: c, lo: lo, hi: hi}
		for d := lo; d <= hi; d++ {
			running[d]++
			capacity[d] += c.Capacity
		}
		if !perSeat && lo <= hi && c.Capacity <= 0 {
			if missing[c.FacilityID] == nil {
				missing[c.FacilityID] = &CostMissingCapacity{FacilityID: c.FacilityID, FacilityName: c.FacilityName}
			}
			missing[c.FacilityID].Classes++
		}
	}

	// usedFrom counts the seats that start being used on each day and stop
	// after it, so a running sum is the seats in use each day.
	usedFrom := make([]int64, p.measured+1)
	usedAt := make(map[uint]int64)
	participants := make(map[uint]bool)
	completed := make(map[uint]bool)
	participantsAt := make(map[atFacility]bool)
	completedAt := make(map[atFacility]bool)
	active := make(map[uint]bool)
	for _, e := range enrollments {
		cd, ok := byID[e.CohortID]
		if !ok {
			continue
		}
		at := atFacility{cd.class.FacilityID, e.UserID}
		loc := location(locations, cd.class.Timezone)
		var end *time.Time
		if e.EndedAt != nil {
			d := DateIn(*e.EndedAt, loc)
			end = &d
			if e.Status == EnrollmentCompleted && p.inPeriod(d) {
				completed[e.UserID] = true
				completedAt[at] = true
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
		usedFrom[lo]++
		usedFrom[hi+1]--
		participants[e.UserID] = true
		participantsAt[at] = true
		if e.EndedAt == nil && p.isToday(hi) {
			active[e.UserID] = true
		}
	}

	available := make([]int64, p.measured)
	for d := range p.measured {
		if running[d] == 0 {
			continue
		}
		m.ClassDays++
		available[d] = capacity[d]
		if perSeat {
			available[d] = *cost.SeatsPurchased
		}
		m.SeatDaysAvailable += available[d]
	}
	for _, used := range usedAt {
		m.SeatDaysUsed += used
	}
	for _, mc := range missing {
		m.MissingCapacity = append(m.MissingCapacity, *mc)
	}
	sort.Slice(m.MissingCapacity, func(i, j int) bool {
		a, b := m.MissingCapacity[i], m.MissingCapacity[j]
		if a.FacilityName != b.FacilityName {
			return a.FacilityName < b.FacilityName
		}
		return a.FacilityID < b.FacilityID
	})
	measurable := len(m.MissingCapacity) == 0

	m.CostToDateCents = m.TotalCents
	if p.measured < p.days {
		m.CostToDateCents = roundCents(float64(m.TotalCents) * float64(p.measured) / float64(p.days))
	}
	if measurable && m.SeatDaysAvailable > 0 {
		used := utilization(m.SeatDaysUsed, m.SeatDaysAvailable)
		percent := used * 100
		unused := roundCents(float64(m.CostToDateCents) * (1 - used))
		m.AverageUtilization, m.UnusedSpendCents = &percent, &unused
	}

	var inUse int64
	for d := range p.measured {
		inUse += usedFrom[d]
		month := p.start.AddDate(0, 0, d).Format("2006-01")
		if len(m.Months) == 0 || m.Months[len(m.Months)-1].Month != month {
			m.Months = append(m.Months, CostMonth{Month: month})
		}
		cm := &m.Months[len(m.Months)-1]
		cm.SeatDaysUsed += inUse
		cm.SeatDaysAvailable += available[d]
	}
	for i, cm := range m.Months {
		if measurable && cm.SeatDaysAvailable > 0 {
			percent := utilization(cm.SeatDaysUsed, cm.SeatDaysAvailable) * 100
			m.Months[i].AverageUtilization = &percent
		}
	}

	m.Participants, m.Completions = len(participants), len(completed)
	m.CostPerParticipantCents = perCents(m.TotalCents, m.Participants)
	m.CostPerCompletionCents = perCents(m.TotalCents, m.Completions)
	m.ActiveResidents = len(active)

	if cost.FacilityID == nil {
		// Each facility with a class running on a day measured, by name, and
		// each where a resident completed in the period after its classes
		// stopped running. Those used no seat, so their share is 0.
		participantsOf, completionsOf := countByFacility(participantsAt), countByFacility(completedAt)
		var shares []CostFacilityShare
		seen := make(map[uint]bool)
		for _, cd := range byID {
			f := cd.class.FacilityID
			if (cd.lo > cd.hi && completionsOf[f] == 0) || seen[f] {
				continue
			}
			seen[f] = true
			shares = append(shares, CostFacilityShare{FacilityID: f, FacilityName: cd.class.FacilityName, SeatDaysUsed: usedAt[f]})
		}
		sort.Slice(shares, func(i, j int) bool {
			if shares[i].FacilityName != shares[j].FacilityName {
				return shares[i].FacilityName < shares[j].FacilityName
			}
			return shares[i].FacilityID < shares[j].FacilityID
		})
		weights := make([]int64, len(shares))
		for i, s := range shares {
			shares[i].Participants = participantsOf[s.FacilityID]
			shares[i].Completions = completionsOf[s.FacilityID]
			weights[i] = s.SeatDaysUsed
		}
		if totals := splitCents(m.TotalCents, weights); totals != nil {
			toDate := splitCents(m.CostToDateCents, weights)
			var unused []int64
			if m.UnusedSpendCents != nil {
				unused = splitCents(*m.UnusedSpendCents, weights)
			}
			for i := range shares {
				shares[i].ShareCents, shares[i].CostToDateShareCents = &totals[i], &toDate[i]
				if unused != nil {
					shares[i].UnusedSpendShareCents = &unused[i]
				}
			}
		}
		m.FacilityShares = shares
	}
	return m
}

// atFacility is a resident at one facility.
type atFacility struct{ facility, user uint }

// countByFacility is how many residents of set are at each facility.
func countByFacility(set map[atFacility]bool) map[uint]int {
	counts := make(map[uint]int)
	for at := range set {
		counts[at.facility]++
	}
	return counts
}

// costPeriod is a cost record's days, counted from 0 on its start date.
type costPeriod struct {
	start time.Time
	// days is every day of the period, measured those up to and including
	// today.
	days, measured int
	// today is today's day of the period, outside 0 to days-1 when today
	// isn't in it.
	today int
}

func newCostPeriod(cost ProgramCost, today time.Time) costPeriod {
	p := costPeriod{start: DateOf(cost.StartDate)}
	p.days = p.index(DateOf(cost.EndDate)) + 1
	p.today = p.index(DateOf(today))
	p.measured = min(max(p.today+1, 0), p.days)
	return p
}

// isToday reports whether day d of the period is today.
func (p costPeriod) isToday(d int) bool {
	return d == p.today && p.today >= 0 && p.today < p.days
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

// utilization is used over available, capped at 1. available is more than 0.
func utilization(used, available int64) float64 {
	return math.Min(float64(used)/float64(available), 1)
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
