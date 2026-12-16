package models

import (
	"slices"
	"sort"
	"time"
)

// The Program Costs export (EN-346): every cost record of the programs it
// covers, from every period, and the programs offered with no record at all.
// Its figures are the cost views', worked out as of one day, so the export
// matches what the views show.

// CostReportProgram is a program the export covers.
type CostReportProgram struct {
	ID   uint
	Name string
	// ProgramTypes is filled in after the program is read.
	ProgramTypes []ProgType `gorm:"-"`
	FundingType  FundingType
	Archived     bool
}

// CostReportOffer is a facility that offers one of the export's programs.
type CostReportOffer struct {
	ProgramID    uint
	FacilityID   uint
	FacilityName string
}

// CostReportScope is what a row of the export is.
type CostReportScope string

const (
	// CostReportFacility is a facility's own record.
	CostReportFacility CostReportScope = "facility"
	// CostReportShare is one facility's share of a statewide record.
	CostReportShare CostReportScope = "share"
	// CostReportUnsplit is a whole statewide record that can't be split yet,
	// because none of its seats has been used.
	CostReportUnsplit CostReportScope = "unsplit"
)

// ProgramCostReportRow is one row of the export.
type ProgramCostReportRow struct {
	CostID  uint
	Program CostReportProgram
	Scope   CostReportScope
	// FacilityName is the facility of the record or the share, empty for an
	// unsplit record.
	FacilityName  string
	PricingMethod PricingMethod
	StartDate     time.Time
	EndDate       time.Time
	// Ended is whether the period ended before the export's day.
	Ended   bool
	Figures CostFigures
}

// CostReportGap is a program a facility offers that no cost record covers.
type CostReportGap struct {
	Program      CostReportProgram
	FacilityName string
}

// ProgramCostReport is the export as of AsOf: Rows by program, facility and
// start, and WithoutCost by program and facility.
type ProgramCostReport struct {
	AsOf        time.Time
	Rows        []ProgramCostReportRow
	WithoutCost []CostReportGap
}

// BuildProgramCostReport is the Program Costs export as of today. programs are
// the programs it covers, and offers the facilities offering them. costs are
// their live records of every period, and usage those records' classes at
// every facility and their enrollments. facilities limits the export to those
// facilities; empty, it covers all of them.
//
// A facility's record is one row. A statewide record is a row for each
// facility in the export that offers the program, used its seats or had a
// resident complete it, with that facility's share, as the program's view at
// the facility shows it. While no seat has been used, there is nothing to
// split it by, so it is one row with the whole record. A facility offering a
// program that no record of any period covers is listed without cost, unless
// the program is archived.
func BuildProgramCostReport(programs []CostReportProgram, offers []CostReportOffer, costs []ProgramCostView, facilities []uint, today time.Time, usage CostUsage) ProgramCostReport {
	today = DateOf(today)
	report := ProgramCostReport{AsOf: today, Rows: []ProgramCostReportRow{}, WithoutCost: []CostReportGap{}}
	inExport := func(facility uint) bool { return len(facilities) == 0 || slices.Contains(facilities, facility) }

	byID := make(map[uint]CostReportProgram, len(programs))
	for _, p := range programs {
		byID[p.ID] = p
	}
	// offeredAt is each program's facilities in the export, by ID.
	offeredAt := make(map[uint]map[uint]string)
	for _, o := range offers {
		if _, ok := byID[o.ProgramID]; !ok || !inExport(o.FacilityID) {
			continue
		}
		if offeredAt[o.ProgramID] == nil {
			offeredAt[o.ProgramID] = make(map[uint]string)
		}
		offeredAt[o.ProgramID][o.FacilityID] = o.FacilityName
	}

	// programAt is a program at one facility.
	type programAt struct{ program, facility uint }
	statewide := make(map[uint]bool)
	ownRecord := make(map[programAt]bool)
	for _, c := range costs {
		p, ok := byID[c.ProgramID]
		if !ok || (c.FacilityID != nil && !inExport(*c.FacilityID)) {
			continue
		}
		classes, enrollments := usage.For(c.ProgramCost)
		m := CalculateCostMetrics(c.ProgramCost, today, classes, enrollments)
		row := ProgramCostReportRow{
			CostID:        c.ID,
			Program:       p,
			PricingMethod: c.PricingMethod,
			StartDate:     DateOf(c.StartDate),
			EndDate:       DateOf(c.EndDate),
			Ended:         DateOf(c.EndDate).Before(today),
		}
		if c.FacilityID != nil {
			ownRecord[programAt{p.ID, *c.FacilityID}] = true
			row.Scope, row.Figures = CostReportFacility, costFigures(m)
			if c.FacilityName != nil {
				row.FacilityName = *c.FacilityName
			}
			report.Rows = append(report.Rows, row)
			continue
		}

		statewide[p.ID] = true
		if m.SeatDaysUsed == 0 {
			// It covers a facility in the export when one offers the program.
			// Exporting every facility, it's listed whatever offers it, so no
			// record's cost is left out.
			if len(facilities) == 0 || len(offeredAt[p.ID]) > 0 {
				row.Scope, row.Figures = CostReportUnsplit, costFigures(m)
				report.Rows = append(report.Rows, row)
			}
			continue
		}
		shareAt := make(map[uint]string, len(offeredAt[p.ID]))
		for id, name := range offeredAt[p.ID] {
			shareAt[id] = name
		}
		for _, s := range m.FacilityShares {
			if (s.SeatDaysUsed > 0 || s.Completions > 0) && inExport(s.FacilityID) {
				shareAt[s.FacilityID] = s.FacilityName
			}
		}
		for id, name := range shareAt {
			share := row
			share.Scope, share.FacilityName, share.Figures = CostReportShare, name, shareFigures(m, id)
			report.Rows = append(report.Rows, share)
		}
	}
	sort.Slice(report.Rows, func(i, j int) bool {
		a, b := report.Rows[i], report.Rows[j]
		switch {
		case a.Program.Name != b.Program.Name:
			return a.Program.Name < b.Program.Name
		case a.Program.ID != b.Program.ID:
			return a.Program.ID < b.Program.ID
		case a.FacilityName != b.FacilityName:
			return a.FacilityName < b.FacilityName
		case !a.StartDate.Equal(b.StartDate):
			return a.StartDate.Before(b.StartDate)
		default:
			return a.CostID < b.CostID
		}
	})

	for programID, at := range offeredAt {
		p := byID[programID]
		if p.Archived || statewide[programID] {
			continue
		}
		for facilityID, name := range at {
			if !ownRecord[programAt{programID, facilityID}] {
				report.WithoutCost = append(report.WithoutCost, CostReportGap{Program: p, FacilityName: name})
			}
		}
	}
	sort.Slice(report.WithoutCost, func(i, j int) bool {
		a, b := report.WithoutCost[i], report.WithoutCost[j]
		switch {
		case a.Program.Name != b.Program.Name:
			return a.Program.Name < b.Program.Name
		case a.Program.ID != b.Program.ID:
			return a.Program.ID < b.Program.ID
		default:
			return a.FacilityName < b.FacilityName
		}
	})
	return report
}
