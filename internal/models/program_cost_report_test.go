package models

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// costReportWorld is newCostWorld's programs and records, for the export.
// Adult Literacy (program 1) is offered at North, South and East, and Welding
// (program 2) at North. Archived Program is offered at East, No Record at
// North and South, and Retired nowhere.
type costReportWorld struct {
	*costWorld
	programs []CostReportProgram
	offers   []CostReportOffer
	costs    []ProgramCostView
}

func newCostReportWorld(t *testing.T) *costReportWorld {
	w := &costReportWorld{costWorld: newCostWorld(t)}
	north, south, east := w.north, w.south, w.east
	w.programs = []CostReportProgram{
		{ID: 1, Name: "Adult Literacy", ProgramTypes: []ProgType{Educational}, FundingType: FederalGrants},
		{ID: 2, Name: "Welding", ProgramTypes: []ProgType{Vocational}, FundingType: StateGrants},
		{ID: 3, Name: "Archived Program", FundingType: Other, Archived: true},
		{ID: 4, Name: "No Record", FundingType: Other},
		{ID: 5, Name: "Retired", FundingType: Other},
	}
	w.offers = []CostReportOffer{
		{ProgramID: 1, FacilityID: north, FacilityName: "North"},
		{ProgramID: 1, FacilityID: south, FacilityName: "South"},
		{ProgramID: 1, FacilityID: east, FacilityName: "East"},
		{ProgramID: 2, FacilityID: north, FacilityName: "North"},
		{ProgramID: 3, FacilityID: east, FacilityName: "East"},
		{ProgramID: 4, FacilityID: north, FacilityName: "North"},
		{ProgramID: 4, FacilityID: south, FacilityName: "South"},
	}
	of := func(program uint, c ProgramCostView) ProgramCostView {
		c.ProgramID = program
		return c
	}
	w.costs = []ProgramCostView{
		// North used 20 seat-days of this one and South 10, of 200.
		w.bulkRecord(nil, "2026-01-01", "2026-01-10", 100000),              // 1
		w.perSeat(&north, "2025-01-01", "2025-12-31", 50000),               // 2, ended before any class
		w.bulkRecord(nil, "2026-02-01", "2026-12-31", 200000),              // 3, upcoming
		of(2, w.bulkRecord(&north, "2026-01-01", "2026-12-31", 365000)),    // 4
		of(5, w.bulkRecord(nil, "2025-01-01", "2025-12-31", 1200)),         // 5, no seat ever used
		of(99, w.bulkRecord(&north, "2026-01-01", "2026-12-31", 99999999)), // 6, not a program in the export
	}
	return w
}

// costReportRows is each row as program, scope, facility, total and the
// record it's from.
func costReportRows(r ProgramCostReport) []string {
	out := []string{}
	for _, row := range r.Rows {
		out = append(out, fmt.Sprintf("%s|%s|%s|%d|%d", row.Program.Name, row.Scope, row.FacilityName, row.Figures.TotalCents, row.CostID))
	}
	return out
}

func costReportGaps(r ProgramCostReport) []string {
	out := []string{}
	for _, g := range r.WithoutCost {
		out = append(out, g.Program.Name+"|"+g.FacilityName)
	}
	return out
}

func TestBuildProgramCostReport(t *testing.T) {
	w := newCostReportWorld(t)
	north, south, east := w.north, w.south, w.east

	for _, tt := range []struct {
		name       string
		facilities []uint
		offers     []CostReportOffer
		rows, gaps []string
	}{
		{
			name: "every facility: a statewide record split into each facility's share, adding up to it",
			rows: []string{
				"Adult Literacy|unsplit||200000|3",
				"Adult Literacy|share|East|0|1",
				"Adult Literacy|facility|North|50000|2",
				"Adult Literacy|share|North|66667|1",
				"Adult Literacy|share|South|33333|1",
				"Retired|unsplit||1200|5",
				"Welding|facility|North|365000|4",
			},
			gaps: []string{"No Record|North", "No Record|South"},
		},
		{
			name:       "one facility: its own records, its shares and the unsplit records covering it",
			facilities: []uint{south},
			rows: []string{
				"Adult Literacy|unsplit||200000|3",
				"Adult Literacy|share|South|33333|1",
			},
			gaps: []string{"No Record|South"},
		},
		{
			name:       "a facility whose share is 0, and an archived program isn't missing a record",
			facilities: []uint{east},
			rows: []string{
				"Adult Literacy|unsplit||200000|3",
				"Adult Literacy|share|East|0|1",
			},
			gaps: []string{},
		},
		{
			name:       "two facilities",
			facilities: []uint{north, east},
			rows: []string{
				"Adult Literacy|unsplit||200000|3",
				"Adult Literacy|share|East|0|1",
				"Adult Literacy|facility|North|50000|2",
				"Adult Literacy|share|North|66667|1",
				"Welding|facility|North|365000|4",
			},
			gaps: []string{"No Record|North"},
		},
		{
			name: "a facility that used seats has its share without offering the program",
			offers: []CostReportOffer{
				{ProgramID: 1, FacilityID: north, FacilityName: "North"},
				{ProgramID: 2, FacilityID: north, FacilityName: "North"},
			},
			rows: []string{
				"Adult Literacy|unsplit||200000|3",
				"Adult Literacy|facility|North|50000|2",
				"Adult Literacy|share|North|66667|1",
				"Adult Literacy|share|South|33333|1",
				"Retired|unsplit||1200|5",
				"Welding|facility|North|365000|4",
			},
			gaps: []string{},
		},
		{
			name:       "an unsplit record covers no facility that doesn't offer its program",
			facilities: []uint{south},
			offers:     []CostReportOffer{{ProgramID: 1, FacilityID: north, FacilityName: "North"}},
			rows:       []string{"Adult Literacy|share|South|33333|1"},
			gaps:       []string{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			offers := w.offers
			if tt.offers != nil {
				offers = tt.offers
			}
			r := BuildProgramCostReport(w.programs, offers, w.costs, tt.facilities, w.today, w.usage)
			assert.Equal(t, tt.rows, costReportRows(r))
			assert.Equal(t, tt.gaps, costReportGaps(r))
			assert.Equal(t, w.today, r.AsOf)
		})
	}

	r := BuildProgramCostReport(w.programs, w.offers, w.costs, nil, w.today, w.usage)
	byRow := make(map[string]ProgramCostReportRow)
	for _, row := range r.Rows {
		byRow[fmt.Sprintf("%d|%s", row.CostID, row.FacilityName)] = row
	}

	// North's share: the money split by seat-days used, the whole record's
	// utilization, and North's own residents.
	northShare := byRow["1|North"]
	assertFigures(t, CostFigures{
		Records: 1, TotalCents: 66667, CostToDateCents: 66667,
		SeatDaysUsed: 30, SeatDaysAvailable: 200, AverageUtilization: percentOf(15),
		UnusedSpendCents: cents(56667), Participants: 2, CostPerParticipantCents: cents(33334),
	}, northShare.Figures, "North's share")
	assert.Equal(t, PricingBulk, northShare.PricingMethod)
	assert.Equal(t, w.date("2026-01-01"), northShare.StartDate)
	assert.Equal(t, w.date("2026-01-10"), northShare.EndDate)
	assert.False(t, northShare.Ended, "it ends today")

	// East offers the program and ran no class, so its share is 0, measured
	// like the record.
	eastShare := byRow["1|East"]
	assert.Zero(t, eastShare.Figures.TotalCents)
	assert.Equal(t, cents(0), eastShare.Figures.UnusedSpendCents)
	assert.InDelta(t, 15, *eastShare.Figures.AverageUtilization, 1e-9)
	assert.Zero(t, eastShare.Figures.Participants)

	// An ended record counts its whole cost; with no class in its period,
	// nothing is measured.
	ended := byRow["2|North"]
	assert.True(t, ended.Ended)
	assert.Equal(t, PricingPerSeat, ended.PricingMethod)
	assert.Equal(t, int64(50000), ended.Figures.CostToDateCents)
	assert.Nil(t, ended.Figures.AverageUtilization)
	assert.Nil(t, ended.Figures.UnusedSpendCents)
	assert.Equal(t, 1, ended.Figures.Unmeasured)

	// An unsplit record is whole: it has its full cost, nothing to date
	// before it starts, and nothing measured.
	upcoming := byRow["3|"]
	assert.Equal(t, CostReportUnsplit, upcoming.Scope)
	assert.False(t, upcoming.Ended)
	assert.Zero(t, upcoming.Figures.CostToDateCents)
	assert.Nil(t, upcoming.Figures.AverageUtilization)
	assert.True(t, byRow["5|"].Ended, "Retired's record ended without a seat used")

	// Welding's record: 10 of its 100 seat-days used, 10 of its 365 days.
	welding := byRow["4|North"]
	require.NotNil(t, welding.Figures.AverageUtilization)
	assert.InDelta(t, 10, *welding.Figures.AverageUtilization, 1e-9)
	assert.Equal(t, int64(10000), welding.Figures.CostToDateCents)
	assert.Equal(t, []ProgType{Vocational}, welding.Program.ProgramTypes)

	empty := BuildProgramCostReport(nil, nil, nil, nil, w.today, w.usage)
	assert.NotNil(t, empty.Rows)
	assert.NotNil(t, empty.WithoutCost)
}

// East's class ended before record 1's period, but a resident completed it
// there in the period. East no longer offers the program, and still has its 0
// share, so the shares' completions add up to the record's.
func TestBuildProgramCostReportCompletionOnly(t *testing.T) {
	w := newCostReportWorld(t)
	dec1, dec31 := w.date("2025-12-01"), w.date("2025-12-31")
	enrolled := w.date("2026-01-01").Add(18 * time.Hour)  // noon in Chicago
	completed := w.date("2026-01-05").Add(18 * time.Hour) // noon in Chicago
	usage := NewCostUsage(
		append(slices.Clone(w.classes), CostClass{ID: 4, ProgramID: w.program, FacilityID: w.east, FacilityName: "East",
			Timezone: "America/Chicago", Capacity: 10, StartDate: dec1, EndDate: &dec31}),
		[]CostEnrollment{
			{UserID: 1, CohortID: 1, Status: Enrolled, EnrolledAt: &enrolled},
			{UserID: 5, CohortID: 4, Status: EnrollmentCompleted, EnrolledAt: &dec1, EndedAt: &completed},
		},
	)
	offers := []CostReportOffer{{ProgramID: 1, FacilityID: w.north, FacilityName: "North"}}
	costs := w.costs[:1]

	for _, tt := range []struct {
		name       string
		facilities []uint
		rows       []string
	}{
		{name: "every facility", rows: []string{"Adult Literacy|share|East|0|1", "Adult Literacy|share|North|100000|1"}},
		{name: "only East", facilities: []uint{w.east}, rows: []string{"Adult Literacy|share|East|0|1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := BuildProgramCostReport(w.programs, offers, costs, tt.facilities, w.today, usage)
			assert.Equal(t, tt.rows, costReportRows(r))
		})
	}

	r := BuildProgramCostReport(w.programs, offers, costs, nil, w.today, usage)
	completions := 0
	for _, row := range r.Rows {
		completions += row.Figures.Completions
	}
	classes, enrollments := usage.For(costs[0].ProgramCost)
	m := CalculateCostMetrics(costs[0].ProgramCost, w.today, classes, enrollments)
	assert.Equal(t, 1, m.Completions)
	assert.Equal(t, m.Completions, completions)
	east := r.Rows[0]
	assert.Equal(t, 1, east.Figures.Completions)
	assert.Equal(t, cents(0), east.Figures.CostPerCompletionCents)
}
