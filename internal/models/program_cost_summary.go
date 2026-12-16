package models

import (
	"slices"
	"sort"
	"time"
)

// Cost views: which of a program's cost records a view shows, and their
// metrics added up across facilities and programs (EN-345). Records are added
// by adding their seat-days first, then dividing, never by averaging
// percentages.

// CostPeriod is which of a program's records a cost view shows.
type CostPeriod string

const (
	// CostPeriodCurrent is the records whose period covers today.
	CostPeriodCurrent CostPeriod = "current"
	// CostPeriodEnded is, with none current, the records that ended last.
	CostPeriodEnded CostPeriod = "ended"
	// CostPeriodUpcoming is, with none current or ended, the records that
	// start next.
	CostPeriodUpcoming CostPeriod = "upcoming"
)

// CostFigures are a view's numbers for one record, for one facility's share
// of a statewide record, or for several of those added up. Money is in cents,
// and a nil figure can't be worked out.
type CostFigures struct {
	// Records is how many records these figures add up.
	Records         int   `json:"records"`
	TotalCents      int64 `json:"total_cents"`
	CostToDateCents int64 `json:"cost_to_date_cents"`
	// SeatDaysUsed and SeatDaysAvailable add up the measured records only:
	// those with a utilization. A record's seat-days used count up to its
	// seat-days available, as its utilization is capped at 100%. A statewide
	// record's are its whole pool's, since its utilization is reported once
	// for every facility.
	SeatDaysUsed      int64 `json:"seat_days_used"`
	SeatDaysAvailable int64 `json:"seat_days_available"`
	// AverageUtilization is SeatDaysUsed / SeatDaysAvailable as a percentage,
	// nil when no record was measured.
	AverageUtilization *float64 `json:"average_utilization"`
	// UnusedSpendCents is the measured records' unused spend, nil when no
	// record was measured. An unsplit record's is left out, like its cost.
	UnusedSpendCents *int64 `json:"unused_spend_cents"`
	// Unmeasured is how many of the records have no utilization: no class
	// has run in the period, a bulk record's class has no capacity, or the
	// period hasn't started. They count toward cost, but not toward
	// utilization or unused spend.
	Unmeasured int `json:"unmeasured"`
	// Unsplit is how many statewide records in a facility's figures can't be
	// split yet, because no seat has been used at any facility. None of their
	// cost is in these figures, but their utilization is.
	Unsplit int `json:"unsplit"`
	// Participants and Completions add up each record's.
	Participants            int    `json:"participants"`
	Completions             int    `json:"completions"`
	CostPerParticipantCents *int64 `json:"cost_per_participant_cents"`
	CostPerCompletionCents  *int64 `json:"cost_per_completion_cents"`
}

// costFigures are a record's figures from its metrics.
func costFigures(m ProgramCostMetrics) CostFigures {
	f := CostFigures{
		Records:         1,
		TotalCents:      m.TotalCents,
		CostToDateCents: m.CostToDateCents,
		Participants:    m.Participants,
		Completions:     m.Completions,
	}
	measure(&f, m, m.UnusedSpendCents)
	return addCostFigures(f)
}

// shareFigures are facility's share of statewide record m: the money split by
// seat-days used, the record's utilization, and the residents counted at the
// facility. A facility where none of the record's classes ran used no seat,
// so its share is 0. While no facility has used a seat, there is nothing to
// split the money by, so only the utilization is there.
func shareFigures(m ProgramCostMetrics, facility uint) CostFigures {
	f := CostFigures{Records: 1}
	if m.SeatDaysUsed == 0 {
		f.Unsplit = 1
		measure(&f, m, nil)
		return addCostFigures(f)
	}
	share, ok := facilityShare(m, facility)
	if !ok {
		share = CostFacilityShare{ShareCents: new(int64), CostToDateShareCents: new(int64)}
		if m.UnusedSpendCents != nil {
			share.UnusedSpendShareCents = new(int64)
		}
	}
	if share.ShareCents == nil || share.CostToDateShareCents == nil {
		f.Unsplit = 1
		measure(&f, m, nil)
		return addCostFigures(f)
	}
	f.TotalCents, f.CostToDateCents = *share.ShareCents, *share.CostToDateShareCents
	f.Participants, f.Completions = share.Participants, share.Completions
	measure(&f, m, share.UnusedSpendShareCents)
	return addCostFigures(f)
}

// measure adds record m's seat-days and unused spend to f when m has a
// utilization, and counts it unmeasured when it doesn't.
func measure(f *CostFigures, m ProgramCostMetrics, unused *int64) {
	if m.AverageUtilization == nil {
		f.Unmeasured = 1
		return
	}
	f.SeatDaysUsed = min(m.SeatDaysUsed, m.SeatDaysAvailable)
	f.SeatDaysAvailable = m.SeatDaysAvailable
	f.UnusedSpendCents = unused
}

// facilityShare is facility's share of statewide record m, if one of the
// record's classes ran there or a resident completed one there.
func facilityShare(m ProgramCostMetrics, facility uint) (CostFacilityShare, bool) {
	for _, s := range m.FacilityShares {
		if s.FacilityID == facility {
			return s, true
		}
	}
	return CostFacilityShare{}, false
}

// addCostFigures adds parts up and works out the figures that divide: the
// utilization from the measured records' seat-days, and the cost per
// participant and per completion from the totals. Only measured records have
// seat-days.
func addCostFigures(parts ...CostFigures) CostFigures {
	var sum CostFigures
	var unused int64
	anyUnused := false
	for _, f := range parts {
		sum.Records += f.Records
		sum.TotalCents += f.TotalCents
		sum.CostToDateCents += f.CostToDateCents
		sum.SeatDaysUsed += f.SeatDaysUsed
		sum.SeatDaysAvailable += f.SeatDaysAvailable
		sum.Unmeasured += f.Unmeasured
		sum.Unsplit += f.Unsplit
		sum.Participants += f.Participants
		sum.Completions += f.Completions
		if f.UnusedSpendCents != nil {
			anyUnused = true
			unused += *f.UnusedSpendCents
		}
	}
	if sum.SeatDaysAvailable > 0 {
		percent := utilization(sum.SeatDaysUsed, sum.SeatDaysAvailable) * 100
		sum.AverageUtilization = &percent
	}
	if anyUnused {
		sum.UnusedSpendCents = &unused
	}
	sum.CostPerParticipantCents = perCents(sum.TotalCents, sum.Participants)
	sum.CostPerCompletionCents = perCents(sum.TotalCents, sum.Completions)
	return sum
}

// PickCostPeriod is which of a view's records it shows on today: those whose
// period covers today; with none, those that ended last; with none, those
// that start next. The period is nil when there are no records.
func PickCostPeriod(costs []ProgramCostView, today time.Time) (*CostPeriod, []ProgramCostView) {
	today = DateOf(today)
	var current, ended, upcoming []ProgramCostView
	for _, c := range costs {
		switch {
		case c.Covers(today):
			current = append(current, c)
		case DateOf(c.EndDate).Before(today):
			ended = append(ended, c)
		default:
			upcoming = append(upcoming, c)
		}
	}
	var period CostPeriod
	var shown []ProgramCostView
	switch {
	case len(current) > 0:
		period, shown = CostPeriodCurrent, current
	case len(ended) > 0:
		end := func(c ProgramCostView) time.Time { return DateOf(c.EndDate) }
		last := end(slices.MaxFunc(ended, func(a, b ProgramCostView) int { return end(a).Compare(end(b)) }))
		period, shown = CostPeriodEnded, slices.DeleteFunc(ended, func(c ProgramCostView) bool { return !end(c).Equal(last) })
	case len(upcoming) > 0:
		start := func(c ProgramCostView) time.Time { return DateOf(c.StartDate) }
		next := start(slices.MinFunc(upcoming, func(a, b ProgramCostView) int { return start(a).Compare(start(b)) }))
		period, shown = CostPeriodUpcoming, slices.DeleteFunc(upcoming, func(c ProgramCostView) bool { return !start(c).Equal(next) })
	default:
		return nil, nil
	}
	return &period, shown
}

// nextCostStart is the earliest start of costs after today, nil when none
// starts after it.
func nextCostStart(costs []ProgramCostView, today time.Time) *time.Time {
	today = DateOf(today)
	var next *time.Time
	for _, c := range costs {
		start := DateOf(c.StartDate)
		if start.After(today) && (next == nil || start.Before(*next)) {
			next = &start
		}
	}
	return next
}

// CostFacility is a facility in a program's cost view.
type CostFacility struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

// ProgramCostRecord is a cost record in a view, with its metrics and its
// figures: its own, or in one facility's view of a statewide record, that
// facility's share.
type ProgramCostRecord struct {
	ProgramCostView
	Metrics ProgramCostMetrics `json:"metrics"`
	Figures CostFigures        `json:"figures"`
}

// CostFacilityFigures is one facility in a program's cost view: the record
// that covers it and the facility's figures, both nil when no record does.
type CostFacilityFigures struct {
	FacilityID   uint         `json:"facility_id"`
	FacilityName string       `json:"facility_name"`
	CostID       *uint        `json:"cost_id"`
	Figures      *CostFigures `json:"figures"`
}

// ProgramCostSummary is a program's cost as one of its views shows it.
type ProgramCostSummary struct {
	// Period is which of the program's records these are, nil when the view
	// has none.
	Period *CostPeriod `json:"period"`
	// NextStartDate is, when the period has ended, the day the next record
	// in the view starts, nil when none is saved yet.
	NextStartDate *time.Time `json:"next_start_date"`
	// Records are the period's records, statewide first, then by facility.
	Records []ProgramCostRecord `json:"records"`
	// Totals add up the records' figures. They are nil with no records.
	Totals *CostFigures `json:"totals"`
	// Facilities is every facility that offers the program or has a record
	// in the period, by name. In one facility's view, it's that facility.
	Facilities []CostFacilityFigures `json:"facilities"`
	// FacilitiesWithCosts is how many of Facilities a record covers.
	FacilitiesWithCosts int `json:"facilities_with_costs"`
}

// SummarizeProgramCosts is a program's cost view on today: its Statewide
// Program View when facility is nil, otherwise its view at that facility.
// costs are the view's records, of every period; offered is the facilities
// that offer the program, and usage its classes and their enrollments.
func SummarizeProgramCosts(costs []ProgramCostView, offered []CostFacility, facility *uint, today time.Time, usage CostUsage) ProgramCostSummary {
	period, shown := PickCostPeriod(costs, today)
	s := ProgramCostSummary{Period: period, Records: []ProgramCostRecord{}, Facilities: []CostFacilityFigures{}}
	if period != nil && *period == CostPeriodEnded {
		s.NextStartDate = nextCostStart(costs, today)
	}
	costs = shown
	names := make(map[uint]string)
	for _, f := range offered {
		names[f.ID] = f.Name
	}
	var statewide *ProgramCostRecord
	own := make(map[uint]ProgramCostRecord)
	for _, c := range costs {
		classes, enrollments := usage.For(c.ProgramCost)
		r := ProgramCostRecord{ProgramCostView: c, Metrics: CalculateCostMetrics(c.ProgramCost, today, classes, enrollments)}
		r.Figures = costFigures(r.Metrics)
		if c.FacilityID == nil {
			if facility != nil {
				r.Figures = shareFigures(r.Metrics, *facility)
			}
			for _, share := range r.Metrics.FacilityShares {
				if _, ok := names[share.FacilityID]; !ok {
					names[share.FacilityID] = share.FacilityName
				}
			}
			statewide = &r
		} else {
			if c.FacilityName != nil {
				names[*c.FacilityID] = *c.FacilityName
			}
			own[*c.FacilityID] = r
		}
		s.Records = append(s.Records, r)
	}
	sort.Slice(s.Records, func(i, j int) bool {
		a, b := s.Records[i], s.Records[j]
		if a.FacilityID == nil || b.FacilityID == nil {
			return a.FacilityID == nil && b.FacilityID != nil
		}
		if names[*a.FacilityID] != names[*b.FacilityID] {
			return names[*a.FacilityID] < names[*b.FacilityID]
		}
		return *a.FacilityID < *b.FacilityID
	})
	if len(s.Records) > 0 {
		parts := make([]CostFigures, 0, len(s.Records))
		for _, r := range s.Records {
			parts = append(parts, r.Figures)
		}
		totals := addCostFigures(parts...)
		s.Totals = &totals
	}

	ids := make([]uint, 0, len(names))
	for id := range names {
		if facility == nil || id == *facility {
			ids = append(ids, id)
		}
	}
	if facility != nil && len(ids) == 0 {
		ids = append(ids, *facility)
	}
	sort.Slice(ids, func(i, j int) bool {
		if names[ids[i]] != names[ids[j]] {
			return names[ids[i]] < names[ids[j]]
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		row := CostFacilityFigures{FacilityID: id, FacilityName: names[id]}
		if r, ok := own[id]; ok {
			row.CostID, row.Figures = &r.ID, &r.Figures
		} else if statewide != nil {
			figures := shareFigures(statewide.Metrics, id)
			row.CostID, row.Figures = &statewide.ID, &figures
		}
		if row.Figures != nil {
			s.FacilitiesWithCosts++
		}
		s.Facilities = append(s.Facilities, row)
	}
	return s
}

// CostProgram is a program in the cost comparison.
type CostProgram struct {
	ProgramID   uint        `json:"program_id"`
	ProgramName string      `json:"program_name"`
	FundingType FundingType `json:"funding_type"`
	// Offered is whether the comparison's facility offers the program (any
	// facility, comparing all of them), and Archived whether it's archived.
	Offered  bool `json:"-"`
	Archived bool `json:"-"`
}

// ProgramCostRow is one program in the cost comparison: its current records'
// pricing methods, whether one is statewide, and their figures added up.
type ProgramCostRow struct {
	CostProgram
	PricingMethods []PricingMethod `json:"pricing_methods"`
	Statewide      bool            `json:"statewide"`
	Figures        CostFigures     `json:"figures"`
}

// FundingTypeCostRow is the programs of one funding type in the cost
// comparison, added up.
type FundingTypeCostRow struct {
	FundingType FundingType `json:"funding_type"`
	Programs    int         `json:"programs"`
	Figures     CostFigures `json:"figures"`
}

// ProgramCostComparison compares programs over their current cost periods.
type ProgramCostComparison struct {
	// Programs are the programs with a current record, by name.
	Programs []ProgramCostRow `json:"programs"`
	// FundingTypes add up Programs by funding type.
	FundingTypes []FundingTypeCostRow `json:"funding_types"`
	// WithoutCost is the programs with no current record, by name. They are
	// listed, not ranked as costing nothing.
	WithoutCost []CostProgram `json:"without_cost"`
	// Totals add up Programs.
	Totals CostFigures `json:"totals"`
}

// CompareProgramCosts compares programs' cost on today, at one facility or,
// when facility is nil, at all of them. programs are the programs to compare,
// in the order to list them; costs the records covering today (those of other
// programs are left out), and usage those records' classes and their
// enrollments.
//
// At one facility, a statewide record counts as that facility's share, and
// only where the facility offers the program or used its seats. A program
// with no record to count is listed without cost when it's offered and not
// archived.
func CompareProgramCosts(programs []CostProgram, costs []ProgramCostView, facility *uint, today time.Time, usage CostUsage) ProgramCostComparison {
	c := ProgramCostComparison{Programs: []ProgramCostRow{}, FundingTypes: []FundingTypeCostRow{}, WithoutCost: []CostProgram{}}
	byProgram := make(map[uint][]ProgramCostView)
	for _, cost := range costs {
		if facility == nil || cost.FacilityID == nil || *cost.FacilityID == *facility {
			byProgram[cost.ProgramID] = append(byProgram[cost.ProgramID], cost)
		}
	}

	byFunding := make(map[FundingType]*FundingTypeCostRow)
	var fundingTypes []FundingType
	var all []CostFigures
	for _, p := range programs {
		row := ProgramCostRow{CostProgram: p, PricingMethods: []PricingMethod{}}
		var parts []CostFigures
		methods := make(map[PricingMethod]bool)
		for _, r := range byProgram[p.ProgramID] {
			classes, enrollments := usage.For(r.ProgramCost)
			m := CalculateCostMetrics(r.ProgramCost, today, classes, enrollments)
			switch {
			case r.FacilityID != nil || facility == nil:
				parts = append(parts, costFigures(m))
			case p.Offered || usedSeatsAt(m, *facility):
				parts = append(parts, shareFigures(m, *facility))
			default:
				continue
			}
			row.Statewide = row.Statewide || r.FacilityID == nil
			methods[r.PricingMethod] = true
		}
		if len(parts) == 0 {
			if p.Offered && !p.Archived {
				c.WithoutCost = append(c.WithoutCost, p)
			}
			continue
		}
		for _, method := range []PricingMethod{PricingPerSeat, PricingBulk} {
			if methods[method] {
				row.PricingMethods = append(row.PricingMethods, method)
			}
		}
		row.Figures = addCostFigures(parts...)
		c.Programs = append(c.Programs, row)
		all = append(all, row.Figures)

		group := byFunding[p.FundingType]
		if group == nil {
			group = &FundingTypeCostRow{FundingType: p.FundingType}
			byFunding[p.FundingType] = group
			fundingTypes = append(fundingTypes, p.FundingType)
		}
		group.Programs++
		group.Figures = addCostFigures(group.Figures, row.Figures)
	}
	sort.Slice(fundingTypes, func(i, j int) bool { return fundingTypes[i] < fundingTypes[j] })
	for _, ft := range fundingTypes {
		c.FundingTypes = append(c.FundingTypes, *byFunding[ft])
	}
	c.Totals = addCostFigures(all...)
	return c
}

// usedSeatsAt reports whether facility used any seat of statewide record m.
func usedSeatsAt(m ProgramCostMetrics, facility uint) bool {
	share, ok := facilityShare(m, facility)
	return ok && share.SeatDaysUsed > 0
}

// CostUsageWindow is when an enrollment has to be open to count toward any of
// costs: from their earliest start to their latest end, with a day more on
// each side, so that it holds in every facility's time zone.
func CostUsageWindow(costs ...ProgramCost) (from, to time.Time) {
	for i, c := range costs {
		start, end := DateOf(c.StartDate), DateOf(c.EndDate)
		if i == 0 || start.Before(from) {
			from = start
		}
		if i == 0 || end.After(to) {
			to = end
		}
	}
	return from.AddDate(0, 0, -1), to.AddDate(0, 0, 2)
}

// CostUsage is the classes that cost records pay for and their enrollments,
// read once for many records.
type CostUsage struct {
	classes     []CostClass
	enrollments map[uint][]CostEnrollment
}

// NewCostUsage indexes classes and their enrollments.
func NewCostUsage(classes []CostClass, enrollments []CostEnrollment) CostUsage {
	u := CostUsage{classes: classes, enrollments: make(map[uint][]CostEnrollment)}
	for _, e := range enrollments {
		u.enrollments[e.CohortID] = append(u.enrollments[e.CohortID], e)
	}
	return u
}

// For is what cost pays for: its program's classes at its facility, or at
// every facility for a statewide record, and their enrollments.
func (u CostUsage) For(cost ProgramCost) ([]CostClass, []CostEnrollment) {
	var classes []CostClass
	var enrollments []CostEnrollment
	for _, c := range u.classes {
		if c.ProgramID == cost.ProgramID && (cost.FacilityID == nil || c.FacilityID == *cost.FacilityID) {
			classes = append(classes, c)
			enrollments = append(enrollments, u.enrollments[c.ID]...)
		}
	}
	return classes, enrollments
}
