package models

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// costWorld is a program offered at North, South and East. North's class has
// residents 1 and 2 and South's has resident 3, all from 1 January 2026 and
// still enrolled; East has no class. Each class has 10 seats.
type costWorld struct {
	t                   *testing.T
	north, south, east  uint
	offered             []CostFacility
	classes             []CostClass
	usage               CostUsage
	today               time.Time
	program             uint
	nextID              uint
	perSeat, bulkRecord func(facility *uint, start, end string, cents int64) ProgramCostView
}

func newCostWorld(t *testing.T) *costWorld {
	w := &costWorld{t: t, north: 1, south: 2, east: 3, program: 1}
	w.offered = []CostFacility{{ID: w.north, Name: "North"}, {ID: w.south, Name: "South"}, {ID: w.east, Name: "East"}}
	w.today = w.date("2026-01-10")
	jan1 := w.date("2026-01-01")
	at := jan1.Add(18 * time.Hour) // noon in Chicago
	w.classes = []CostClass{
		{ID: 1, ProgramID: w.program, FacilityID: w.north, FacilityName: "North", Timezone: "America/Chicago", Capacity: 10, StartDate: jan1},
		{ID: 2, ProgramID: w.program, FacilityID: w.south, FacilityName: "South", Timezone: "America/Chicago", Capacity: 10, StartDate: jan1},
		{ID: 3, ProgramID: 2, FacilityID: w.north, FacilityName: "North", Timezone: "America/Chicago", Capacity: 10, StartDate: jan1},
	}
	w.usage = NewCostUsage(w.classes,
		[]CostEnrollment{
			{UserID: 1, CohortID: 1, Status: Enrolled, EnrolledAt: &at},
			{UserID: 2, CohortID: 1, Status: Enrolled, EnrolledAt: &at},
			{UserID: 3, CohortID: 2, Status: Enrolled, EnrolledAt: &at},
			{UserID: 4, CohortID: 3, Status: Enrolled, EnrolledAt: &at},
		},
	)
	record := func(method PricingMethod) func(facility *uint, start, end string, cents int64) ProgramCostView {
		return func(facility *uint, start, end string, cents int64) ProgramCostView {
			w.nextID++
			c := ProgramCost{DatabaseFields: DatabaseFields{ID: w.nextID}, ProgramID: w.program, FacilityID: facility,
				PricingMethod: method, StartDate: w.date(start), EndDate: w.date(end)}
			if method == PricingPerSeat {
				seats := int64(5)
				price := cents / seats
				c.SeatsPurchased, c.PricePerSeatCents = &seats, &price
			} else {
				c.TotalAmountCents = &cents
			}
			view := ProgramCostView{ProgramCost: c, TotalCents: c.TotalCents()}
			for _, f := range w.offered {
				if facility != nil && f.ID == *facility {
					view.FacilityName = &f.Name
				}
			}
			return view
		}
	}
	w.perSeat, w.bulkRecord = record(PricingPerSeat), record(PricingBulk)
	return w
}

func (w *costWorld) date(s string) time.Time {
	d, err := time.Parse(CostDateFormat, s)
	require.NoError(w.t, err)
	return d
}

func cents(n int64) *int64 { return &n }

func percentOf(p float64) *float64 { return &p }

// assertFigures compares figures, with utilization to within rounding.
func assertFigures(t *testing.T, want, got CostFigures, msg string) {
	t.Helper()
	if want.AverageUtilization == nil {
		assert.Nil(t, got.AverageUtilization, msg)
	} else if assert.NotNil(t, got.AverageUtilization, msg) {
		assert.InDelta(t, *want.AverageUtilization, *got.AverageUtilization, 1e-9, msg)
	}
	want.AverageUtilization, got.AverageUtilization = nil, nil
	assert.Equal(t, want, got, msg)
}

func TestPickCostPeriod(t *testing.T) {
	w := newCostWorld(t)
	north, south := w.north, w.south
	ids := func(costs []ProgramCostView) []uint {
		var out []uint
		for _, c := range costs {
			out = append(out, c.ID)
		}
		return out
	}
	old := w.bulkRecord(&north, "2024-01-01", "2024-12-31", 100)        // 1
	lastNorth := w.bulkRecord(&north, "2025-01-01", "2025-12-31", 100)  // 2
	lastSouth := w.bulkRecord(&south, "2025-06-01", "2025-12-31", 100)  // 3
	current := w.bulkRecord(&north, "2026-01-01", "2026-01-10", 100)    // 4, its last day
	nextNorth := w.bulkRecord(&north, "2026-01-11", "2026-12-31", 100)  // 5, from tomorrow
	nextSouth := w.bulkRecord(&south, "2026-01-11", "2026-03-31", 100)  // 6
	later := w.bulkRecord(&south, "2026-04-01", "2026-12-31", 100)      // 7
	todayOnly := w.bulkRecord(&south, "2026-01-10", "2026-01-10", 100)  // 8
	startsToday := w.bulkRecord(nil, "2026-01-10", "2026-01-31", 100)   // 9
	endedYesterday := w.bulkRecord(nil, "2025-12-01", "2026-01-09", 50) // 10

	for _, tt := range []struct {
		name   string
		costs  []ProgramCostView
		period *CostPeriod
		want   []uint
	}{
		{"none", nil, nil, nil},
		{"current", []ProgramCostView{old, current, nextNorth, todayOnly}, ptrTo(CostPeriodCurrent), []uint{4, 8}},
		{"current_from_today", []ProgramCostView{startsToday, endedYesterday}, ptrTo(CostPeriodCurrent), []uint{9}},
		{"ended_last", []ProgramCostView{old, lastNorth, lastSouth, nextNorth}, ptrTo(CostPeriodEnded), []uint{2, 3}},
		{"ended_yesterday", []ProgramCostView{endedYesterday, lastNorth}, ptrTo(CostPeriodEnded), []uint{10}},
		{"upcoming_next", []ProgramCostView{later, nextNorth, nextSouth}, ptrTo(CostPeriodUpcoming), []uint{5, 6}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			period, costs := PickCostPeriod(tt.costs, w.today)
			assert.Equal(t, tt.period, period)
			assert.Equal(t, tt.want, ids(costs))
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

// Figures are added up by adding seat-days first, then dividing. A record
// over 100% counts as 100%, so it can't make up for another's empty seats,
// and an unmeasured record counts toward cost only.
func TestAddCostFigures(t *testing.T) {
	measured := func(total, toDate, used, available, unused int64, participants, completions int) CostFigures {
		m := ProgramCostMetrics{TotalCents: total, CostToDateCents: toDate, SeatDaysUsed: used, SeatDaysAvailable: available,
			AverageUtilization: percentOf(utilization(used, available) * 100), UnusedSpendCents: &unused,
			Participants: participants, Completions: completions}
		return costFigures(m)
	}
	unmeasured := CostFigures{Records: 1, TotalCents: 600, CostToDateCents: 300, Unmeasured: 1, Participants: 1, Completions: 1}

	a := measured(1000, 500, 20, 100, 400, 2, 1)
	over := measured(1000, 500, 300, 100, 0, 3, 0) // 300%: counts as 100 of 100
	assertFigures(t, CostFigures{Records: 1, TotalCents: 1000, CostToDateCents: 500, SeatDaysUsed: 100, SeatDaysAvailable: 100,
		AverageUtilization: percentOf(100), UnusedSpendCents: cents(0), Participants: 3,
		CostPerParticipantCents: cents(333)}, over, "a record over its seats")

	assertFigures(t, CostFigures{Records: 3, TotalCents: 2600, CostToDateCents: 1300, SeatDaysUsed: 120, SeatDaysAvailable: 200,
		AverageUtilization: percentOf(60), UnusedSpendCents: cents(400), Unmeasured: 1, Participants: 6, Completions: 2,
		CostPerParticipantCents: cents(433), CostPerCompletionCents: cents(1300)},
		addCostFigures(a, over, unmeasured), "added up")

	assertFigures(t, CostFigures{Records: 1, TotalCents: 600, CostToDateCents: 300, Unmeasured: 1, Participants: 1, Completions: 1,
		CostPerParticipantCents: cents(600), CostPerCompletionCents: cents(600)},
		addCostFigures(unmeasured), "nothing measured")

	assert.Equal(t, CostFigures{}, addCostFigures(), "nothing")

	// Adding sums again gives the same as adding the parts at once.
	assertFigures(t, addCostFigures(a, over, unmeasured), addCostFigures(addCostFigures(a, over), unmeasured), "added in steps")
}

// The Statewide Program View of a program with a record for North and one for
// South, both 1 to 20 January, on the 10th. East offers the program but has
// no record.
func TestSummarizeProgramCostsByFacility(t *testing.T) {
	w := newCostWorld(t)
	north, south := w.north, w.south
	costs := []ProgramCostView{
		w.perSeat(&south, "2026-01-01", "2026-01-20", 2000), // 5 seats at 400
		w.bulkRecord(&north, "2026-01-01", "2026-01-20", 2000),
	}
	s := SummarizeProgramCosts(costs, w.offered, nil, w.today, w.usage)
	assert.Equal(t, CostPeriodCurrent, *s.Period)
	assert.Nil(t, s.NextStartDate)

	require.Len(t, s.Records, 2)
	assert.Equal(t, "North", *s.Records[0].FacilityName, "records by facility")
	assert.Equal(t, "South", *s.Records[1].FacilityName)

	// North: 2 residents on 10 seats for 10 days. South: 1 on 5 seats.
	northFigures := CostFigures{Records: 1, TotalCents: 2000, CostToDateCents: 1000, SeatDaysUsed: 20, SeatDaysAvailable: 100,
		AverageUtilization: percentOf(20), UnusedSpendCents: cents(800), Participants: 2, CostPerParticipantCents: cents(1000)}
	southFigures := CostFigures{Records: 1, TotalCents: 2000, CostToDateCents: 1000, SeatDaysUsed: 10, SeatDaysAvailable: 50,
		AverageUtilization: percentOf(20), UnusedSpendCents: cents(800), Participants: 1, CostPerParticipantCents: cents(2000)}
	assertFigures(t, northFigures, s.Records[0].Figures, "North")
	assertFigures(t, southFigures, s.Records[1].Figures, "South")
	assert.Equal(t, int64(20), s.Records[0].Metrics.SeatDaysUsed, "the metrics come along")

	require.NotNil(t, s.Totals)
	assertFigures(t, CostFigures{Records: 2, TotalCents: 4000, CostToDateCents: 2000, SeatDaysUsed: 30, SeatDaysAvailable: 150,
		AverageUtilization: percentOf(20), UnusedSpendCents: cents(1600), Participants: 3, CostPerParticipantCents: cents(1333)},
		*s.Totals, "totals")

	require.Len(t, s.Facilities, 3)
	assert.Equal(t, CostFacilityFigures{FacilityID: w.east, FacilityName: "East"}, s.Facilities[0], "no record")
	assert.Equal(t, "North", s.Facilities[1].FacilityName)
	assert.Equal(t, costs[1].ID, *s.Facilities[1].CostID)
	assertFigures(t, northFigures, *s.Facilities[1].Figures, "North's row")
	assert.Equal(t, costs[0].ID, *s.Facilities[2].CostID)
	assert.Equal(t, 2, s.FacilitiesWithCosts)
}

// A statewide record covers every facility. Each facility's figures are its
// share of the money, split by seat-days used, with the record's utilization.
// East ran no class, so it used no seat and its share is 0.
func TestSummarizeProgramCostsStatewide(t *testing.T) {
	w := newCostWorld(t)
	statewide := w.bulkRecord(nil, "2026-01-01", "2026-01-20", 2000)

	// North uses 20 seat-days and South 10, of 200 available: 15%.
	s := SummarizeProgramCosts([]ProgramCostView{statewide}, w.offered, nil, w.today, w.usage)
	record := CostFigures{Records: 1, TotalCents: 2000, CostToDateCents: 1000, SeatDaysUsed: 30, SeatDaysAvailable: 200,
		AverageUtilization: percentOf(15), UnusedSpendCents: cents(850), Participants: 3, CostPerParticipantCents: cents(667)}
	require.Len(t, s.Records, 1)
	assertFigures(t, record, s.Records[0].Figures, "the record")
	assertFigures(t, record, *s.Totals, "totals")

	east := CostFigures{Records: 1, SeatDaysUsed: 30, SeatDaysAvailable: 200, AverageUtilization: percentOf(15), UnusedSpendCents: cents(0)}
	north := CostFigures{Records: 1, TotalCents: 1333, CostToDateCents: 667, SeatDaysUsed: 30, SeatDaysAvailable: 200,
		AverageUtilization: percentOf(15), UnusedSpendCents: cents(567), Participants: 2, CostPerParticipantCents: cents(667)}
	south := CostFigures{Records: 1, TotalCents: 667, CostToDateCents: 333, SeatDaysUsed: 30, SeatDaysAvailable: 200,
		AverageUtilization: percentOf(15), UnusedSpendCents: cents(283), Participants: 1, CostPerParticipantCents: cents(667)}
	require.Len(t, s.Facilities, 3)
	for i, want := range []CostFigures{east, north, south} {
		row := s.Facilities[i]
		assert.Equal(t, statewide.ID, *row.CostID, row.FacilityName)
		assertFigures(t, want, *row.Figures, row.FacilityName)
	}
	assert.Equal(t, 3, s.FacilitiesWithCosts)

	// South's view shows South's share.
	s = SummarizeProgramCosts([]ProgramCostView{statewide}, w.offered, &w.south, w.today, w.usage)
	require.Len(t, s.Records, 1)
	assertFigures(t, south, s.Records[0].Figures, "South's view of the record")
	assertFigures(t, south, *s.Totals, "South's totals")
	require.Len(t, s.Facilities, 1)
	assert.Equal(t, "South", s.Facilities[0].FacilityName)
	assert.Equal(t, 1, s.FacilitiesWithCosts)

	// With no seat used anywhere there is nothing to split the money by, but
	// the record's utilization still shows: 0 of 200 seat-days.
	unused := NewCostUsage(w.classes, nil)
	s = SummarizeProgramCosts([]ProgramCostView{statewide}, w.offered, &w.south, w.today, unused)
	unsplit := CostFigures{Records: 1, Unsplit: 1, SeatDaysAvailable: 200, AverageUtilization: percentOf(0)}
	assertFigures(t, unsplit, s.Records[0].Figures, "unsplit")
	assertFigures(t, unsplit, *s.Totals, "unsplit totals")
	assertFigures(t, CostFigures{Records: 2, TotalCents: 667, CostToDateCents: 333, SeatDaysUsed: 30, SeatDaysAvailable: 400,
		AverageUtilization: percentOf(7.5), UnusedSpendCents: cents(283), Unsplit: 1, Participants: 1, CostPerParticipantCents: cents(667)},
		addCostFigures(south, unsplit), "an unsplit record adds its seat-days but none of its money")

	// With no class running either, nothing measures it.
	s = SummarizeProgramCosts([]ProgramCostView{statewide}, w.offered, &w.south, w.today, NewCostUsage(nil, nil))
	assertFigures(t, CostFigures{Records: 1, Unsplit: 1, Unmeasured: 1}, s.Records[0].Figures, "unsplit and unmeasured")
}

// One facility's view shows its own record, and a facility with no record
// gets an empty view that still names it.
func TestSummarizeProgramCostsAtFacility(t *testing.T) {
	w := newCostWorld(t)
	north := w.north
	own := w.bulkRecord(&north, "2026-01-01", "2026-01-20", 2000)

	s := SummarizeProgramCosts([]ProgramCostView{own}, w.offered, &north, w.today, w.usage)
	require.Len(t, s.Records, 1)
	assert.Equal(t, int64(1000), s.Totals.CostToDateCents)
	require.Len(t, s.Facilities, 1)
	assert.Equal(t, own.ID, *s.Facilities[0].CostID)

	s = SummarizeProgramCosts(nil, w.offered, &w.east, w.today, w.usage)
	assert.Nil(t, s.Period)
	assert.Empty(t, s.Records)
	assert.Nil(t, s.Totals)
	assert.Equal(t, []CostFacilityFigures{{FacilityID: w.east, FacilityName: "East"}}, s.Facilities)
	assert.Zero(t, s.FacilitiesWithCosts)

	// A facility that no longer offers the program, with no record, is named
	// only by its ID.
	missing := uint(99)
	s = SummarizeProgramCosts(nil, w.offered, &missing, w.today, w.usage)
	assert.Equal(t, []CostFacilityFigures{{FacilityID: missing}}, s.Facilities)
}

// A view whose period has ended says when its next record starts, so the
// prompt to add one doesn't lead to an overlap.
func TestSummarizeProgramCostsNextStart(t *testing.T) {
	w := newCostWorld(t)
	north, south := w.north, w.south
	ended := w.bulkRecord(&north, "2025-01-01", "2025-12-31", 100)
	later := w.bulkRecord(&south, "2026-03-01", "2026-12-31", 100)
	sooner := w.bulkRecord(&north, "2026-02-01", "2026-12-31", 100)

	s := SummarizeProgramCosts([]ProgramCostView{later, ended, sooner}, w.offered, nil, w.today, w.usage)
	assert.Equal(t, CostPeriodEnded, *s.Period)
	assert.Equal(t, ended.ID, s.Records[0].ID)
	assert.Equal(t, w.date("2026-02-01"), *s.NextStartDate)

	s = SummarizeProgramCosts([]ProgramCostView{ended}, w.offered, nil, w.today, w.usage)
	assert.Nil(t, s.NextStartDate, "none saved")

	s = SummarizeProgramCosts([]ProgramCostView{later}, w.offered, nil, w.today, w.usage)
	assert.Equal(t, CostPeriodUpcoming, *s.Period)
	assert.Nil(t, s.NextStartDate, "only an ended period has a next start")
}

// Programs are compared over their current records. At one facility, a
// statewide record counts as that facility's share, and another facility's
// record doesn't count.
func TestCompareProgramCosts(t *testing.T) {
	w := newCostWorld(t)
	north, south := w.north, w.south
	adult := CostProgram{ProgramID: 1, ProgramName: "Adult Literacy", FundingType: FederalGrants, Offered: true}
	barbering := CostProgram{ProgramID: 2, ProgramName: "Barbering", FundingType: StateGrants, Offered: true}
	cooking := CostProgram{ProgramID: 3, ProgramName: "Cooking", FundingType: FederalGrants, Offered: true}
	dance := CostProgram{ProgramID: 4, ProgramName: "Dance", FundingType: Other, Offered: true}

	w.program = 1
	adultNorth := w.bulkRecord(&north, "2026-01-01", "2026-01-20", 2000)
	adultSouth := w.perSeat(&south, "2026-01-01", "2026-01-20", 2000)
	w.program = 2
	barberingStatewide := w.bulkRecord(nil, "2026-01-01", "2026-01-20", 1000)
	w.program = 3
	cookingNorth := w.perSeat(&north, "2026-01-01", "2026-01-20", 500)
	costs := []ProgramCostView{cookingNorth, barberingStatewide, adultSouth, adultNorth}
	programs := []CostProgram{adult, barbering, cooking, dance}

	names := func(rows []ProgramCostRow) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.ProgramName)
		}
		return out
	}

	c := CompareProgramCosts(programs, costs, nil, w.today, w.usage)
	assert.Equal(t, []string{"Adult Literacy", "Barbering", "Cooking"}, names(c.Programs), "in the order given")
	assert.Equal(t, []CostProgram{dance}, c.WithoutCost)
	assert.Equal(t, []PricingMethod{PricingPerSeat, PricingBulk}, c.Programs[0].PricingMethods)
	assert.False(t, c.Programs[0].Statewide)
	assert.True(t, c.Programs[1].Statewide)
	assert.Equal(t, int64(4000), c.Programs[0].Figures.TotalCents, "both of Adult Literacy's records")
	assert.Equal(t, 2, c.Programs[0].Figures.Records)
	// Barbering's class is at North, with resident 4: 10 of 100 seat-days.
	assert.InDelta(t, 10, *c.Programs[1].Figures.AverageUtilization, 1e-9)
	// Cooking has no class of its own, so nothing measures it.
	assert.Equal(t, 1, c.Programs[2].Figures.Unmeasured)
	assert.Nil(t, c.Programs[2].Figures.AverageUtilization)

	require.Len(t, c.FundingTypes, 2)
	assert.Equal(t, FederalGrants, c.FundingTypes[0].FundingType)
	assert.Equal(t, 2, c.FundingTypes[0].Programs)
	assertFigures(t, addCostFigures(c.Programs[0].Figures, c.Programs[2].Figures), c.FundingTypes[0].Figures, "Federal Grants")
	assert.Equal(t, StateGrants, c.FundingTypes[1].FundingType)
	assertFigures(t, c.Programs[1].Figures, c.FundingTypes[1].Figures, "State Grants")
	assertFigures(t, addCostFigures(c.Programs[0].Figures, c.Programs[1].Figures, c.Programs[2].Figures), c.Totals, "totals")
	assert.Equal(t, int64(5500), c.Totals.TotalCents)

	// At South: Adult Literacy's South record only, and South's share of
	// Barbering, which is 0 because its only class is at North. Cooking has
	// no record at South.
	c = CompareProgramCosts(programs, costs, &south, w.today, w.usage)
	assert.Equal(t, []string{"Adult Literacy", "Barbering"}, names(c.Programs))
	assert.Equal(t, []CostProgram{cooking, dance}, c.WithoutCost)
	assert.Equal(t, []PricingMethod{PricingPerSeat}, c.Programs[0].PricingMethods)
	assert.Equal(t, int64(2000), c.Programs[0].Figures.TotalCents)
	assert.Zero(t, c.Programs[1].Figures.TotalCents)
	assert.Equal(t, int64(2000), c.Totals.TotalCents)

	// A statewide record counts at a facility that offers the program, even
	// archived, or that used its seats; otherwise it isn't listed there. A
	// program with no record is listed without cost only when it's offered
	// and not archived.
	archived := func(p CostProgram) CostProgram { p.Archived = true; return p }
	notOffered := func(p CostProgram) CostProgram { p.Offered = false; return p }
	c = CompareProgramCosts([]CostProgram{archived(barbering), archived(dance)}, costs, &south, w.today, w.usage)
	assert.Equal(t, []string{"Barbering"}, names(c.Programs), "archived but offered")
	assert.Empty(t, c.WithoutCost, "archived")
	c = CompareProgramCosts([]CostProgram{notOffered(barbering), notOffered(dance)}, costs, &south, w.today, w.usage)
	assert.Empty(t, c.Programs, "South doesn't offer Barbering and used none of its seats")
	assert.Empty(t, c.WithoutCost, "not offered")
	c = CompareProgramCosts([]CostProgram{notOffered(barbering)}, costs, &north, w.today, w.usage)
	assert.Equal(t, []string{"Barbering"}, names(c.Programs), "North used Barbering's seats")
	assert.Equal(t, int64(1000), c.Programs[0].Figures.TotalCents)

	// Nothing to compare.
	c = CompareProgramCosts(nil, nil, nil, w.today, w.usage)
	assert.Empty(t, c.Programs)
	assert.NotNil(t, c.Programs)
	assert.NotNil(t, c.FundingTypes)
	assert.NotNil(t, c.WithoutCost)
	assert.Equal(t, CostFigures{}, c.Totals)
}

func TestCostUsageFor(t *testing.T) {
	w := newCostWorld(t)
	north := w.north
	classIDs := func(classes []CostClass) []uint {
		var out []uint
		for _, c := range classes {
			out = append(out, c.ID)
		}
		return out
	}
	users := func(enrollments []CostEnrollment) []uint {
		var out []uint
		for _, e := range enrollments {
			out = append(out, e.UserID)
		}
		return out
	}

	classes, enrollments := w.usage.For(ProgramCost{ProgramID: 1, FacilityID: &north})
	assert.Equal(t, []uint{1}, classIDs(classes))
	assert.Equal(t, []uint{1, 2}, users(enrollments))

	classes, enrollments = w.usage.For(ProgramCost{ProgramID: 1})
	assert.Equal(t, []uint{1, 2}, classIDs(classes), "statewide: every facility")
	assert.Equal(t, []uint{1, 2, 3}, users(enrollments))

	classes, enrollments = w.usage.For(ProgramCost{ProgramID: 9})
	assert.Empty(t, classes)
	assert.Empty(t, enrollments)
}

// Usage is read for the records' dates, with a day more on each side for
// facility time zones.
func TestCostUsageWindow(t *testing.T) {
	w := newCostWorld(t)
	north := w.north
	early := w.bulkRecord(&north, "2026-01-01", "2026-01-20", 100)
	late := w.bulkRecord(nil, "2026-03-01", "2026-12-31", 100)

	from, to := CostUsageWindow(late.ProgramCost, early.ProgramCost)
	assert.Equal(t, w.date("2025-12-31"), from)
	assert.Equal(t, w.date("2027-01-02"), to)

	// Hawaii's last moment of the end date is still before to, and Kiribati's
	// first moment of the start date is after from.
	hawaii, _ := time.LoadLocation("Pacific/Honolulu")
	kiribati, _ := time.LoadLocation("Pacific/Kiritimati")
	assert.True(t, time.Date(2026, 12, 31, 23, 59, 59, 0, hawaii).Before(to))
	assert.True(t, time.Date(2026, 1, 1, 0, 0, 0, 0, kiribati).After(from))
}
