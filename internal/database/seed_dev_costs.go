package database

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"gorm.io/gorm"
)

// costDemo is a program of the cost demo: its classes and cost records show
// one state of the cost views and the Program Costs export. Unlike the rest of
// the sample data nothing is random but the class schedules, and the dates are
// days from today, so every state is there whenever it's seeded.
type costDemo struct {
	name        string
	programType models.ProgType
	fundingType models.FundingType
	description string
	// offeredAt is the demo facilities that offer it: 0 is the one with the
	// most residents, 1 the next.
	offeredAt []int
	classes   []costDemoClass
	costs     []costDemoCost
}

// costDemoClass is a class with one cohort at a demo facility, from start to
// end in days from today. Its first residents are enrolled from its start:
// completed of them finish on its last day and dropped of them leave halfway
// through what has run. The rest are still enrolled, so a Completed class has
// none.
type costDemoClass struct {
	facility   int
	status     models.ClassStatus
	capacity   int64
	start, end int
	residents  int
	completed  int
	dropped    int
}

// costDemoCost is a cost record of a demo facility, or statewide, from start
// to end in days from today: per seat when seats is set, bulk otherwise.
type costDemoCost struct {
	statewide  bool
	facility   int
	start, end int
	seats      int64
	// cents is the price per seat, or the bulk total.
	cents int64
}

var costDemos = []costDemo{
	{
		// Per seat: a current record after an ended one. The second facility
		// offers it with no record.
		name: "Welding Certification", programType: models.Vocational, fundingType: models.StateGrants,
		description: "Hands-on welding training toward an industry certification.",
		offeredAt:   []int{0, 1},
		classes: []costDemoClass{
			{facility: 0, status: models.Completed, capacity: 12, start: -400, end: -220, residents: 6, completed: 4, dropped: 2},
			{facility: 0, status: models.Active, capacity: 12, start: -60, end: 120, residents: 7, dropped: 1},
		},
		costs: []costDemoCost{
			{facility: 0, start: -400, end: -201, seats: 12, cents: 150000},
			{facility: 0, start: -200, end: 164, seats: 12, cents: 150000},
		},
	},
	{
		// Statewide, split between the facilities by the seats used at each.
		name: "Adult Basic Education", programType: models.Educational, fundingType: models.FederalGrants,
		description: "Reading, writing and math toward a high school equivalency.",
		offeredAt:   []int{0, 1},
		classes: []costDemoClass{
			{facility: 0, status: models.Active, capacity: 20, start: -90, end: 90, residents: 7, dropped: 1},
			{facility: 1, status: models.Active, capacity: 15, start: -75, end: 105, residents: 4},
		},
		costs: []costDemoCost{{statewide: true, start: -90, end: 274, cents: 4800000}},
	},
	{
		// Statewide with no class run yet, so not split: a current record
		// with no active class, after an ended one that used no seat.
		name: "Reentry Planning", programType: models.LifeSkills, fundingType: models.InmateWelfare,
		description: "Planning for housing, work and support after release.",
		offeredAt:   []int{0, 1},
		classes:     []costDemoClass{{facility: 0, status: models.Scheduled, capacity: 15, start: 20, end: 110}},
		costs: []costDemoCost{
			{statewide: true, start: -200, end: -31, cents: 300000},
			{statewide: true, start: -30, end: 334, cents: 1200000},
		},
	},
	{
		// Per seat, with more residents in the class than seats purchased.
		name: "Peer Recovery Coaching", programType: models.MentalHealth, fundingType: models.NonProfitOrgs,
		description: "Peer-led coaching for recovery from substance use.",
		offeredAt:   []int{0},
		classes:     []costDemoClass{{facility: 0, status: models.Active, capacity: 15, start: -45, end: 135, residents: 6}},
		costs:       []costDemoCost{{facility: 0, start: -45, end: 134, seats: 4, cents: 80000}},
	},
	{
		// Bulk, with a class that has no capacity, so utilization can't be
		// worked out.
		name: "Barbering", programType: models.Vocational, fundingType: models.EduGrants,
		description: "Barbering skills toward a state license.",
		offeredAt:   []int{1},
		classes:     []costDemoClass{{facility: 1, status: models.Active, capacity: 0, start: -30, end: 150, residents: 4}},
		costs:       []costDemoCost{{facility: 1, start: -30, end: 149, cents: 900000}},
	},
	{
		// An ended record with no record after it.
		name: "Restorative Justice", programType: models.Therapeutic, fundingType: models.Other,
		description: "Understanding harm and making amends.",
		offeredAt:   []int{0},
		classes:     []costDemoClass{{facility: 0, status: models.Completed, capacity: 10, start: -300, end: -60, residents: 6, completed: 5, dropped: 1}},
		costs:       []costDemoCost{{facility: 0, start: -300, end: -30, cents: 600000}},
	},
	{
		// An ended record with an upcoming one after it.
		name: "Creative Writing", programType: models.Educational, fundingType: models.NonProfitOrgs,
		description: "Poetry, fiction and memoir writing workshop.",
		offeredAt:   []int{0},
		classes: []costDemoClass{
			{facility: 0, status: models.Completed, capacity: 12, start: -190, end: -20, residents: 5, completed: 4, dropped: 1},
			{facility: 0, status: models.Scheduled, capacity: 12, start: 21, end: 200},
		},
		costs: []costDemoCost{
			{facility: 0, start: -200, end: -10, cents: 450000},
			{facility: 0, start: 21, end: 385, cents: 500000},
		},
	},
	{
		// Only an upcoming record.
		name: "Horticulture", programType: models.Vocational, fundingType: models.StateGrants,
		description: "Greenhouse and landscaping skills.",
		offeredAt:   []int{0, 1},
		classes:     []costDemoClass{{facility: 1, status: models.Scheduled, capacity: 10, start: 14, end: 180}},
		costs:       []costDemoCost{{statewide: true, start: 14, end: 378, cents: 720000}},
	},
	{
		// No cost record at all.
		name: "Music Therapy", programType: models.Therapeutic, fundingType: models.Other,
		description: "Music as a way to manage stress and emotions.",
		offeredAt:   []int{0, 1},
	},
}

// seedCostDemo adds the cost demo at the two facilities with the most
// residents, enrolling them in its classes in order of id. Its classes are
// taught by the facility's instructors in slots booked in week.
func seedCostDemo(tx *gorm.DB, facilities []models.Facility, residents []devUser, instructors map[uint][]uint, week *sampleWeek, adminEmail string, now time.Time) error {
	at := costDemoFacilities(facilities, residents)
	residentsAt := make(map[uint][]devUser)
	for _, r := range residents {
		residentsAt[r.FacilityID] = append(residentsAt[r.FacilityID], r)
	}
	for _, rs := range residentsAt {
		slices.SortFunc(rs, func(a, b devUser) int { return cmp.Compare(a.ID, b.ID) })
	}
	rooms := make(map[uint][]models.Room)
	for _, f := range at {
		var rs []models.Room
		if err := tx.Where("facility_id = ?", f.ID).Order("id").Find(&rs).Error; err != nil {
			return fmt.Errorf("find the rooms of facility %d: %w", f.ID, err)
		}
		rooms[f.ID] = rs
	}
	today := models.DateOf(now)

	for i, demo := range costDemos {
		program := models.Program{Name: demo.name, Description: demo.description, FundingType: demo.fundingType, IsActive: true}
		if err := tx.Create(&program).Error; err != nil {
			return fmt.Errorf("create program %s: %w", program.Name, err)
		}
		if err := tx.Create(&models.ProgramType{ProgramType: demo.programType, ProgramID: program.ID}).Error; err != nil {
			return fmt.Errorf("create program type for program %d: %w", program.ID, err)
		}
		if err := tx.Create(&models.ProgramCreditType{CreditType: models.Completion, ProgramID: program.ID}).Error; err != nil {
			return fmt.Errorf("create credit type for program %d: %w", program.ID, err)
		}
		owner := sampleProgramOwners[i%len(sampleProgramOwners)]
		offered := make(map[uint]bool)
		for _, f := range demo.offeredAt {
			// With one facility, both demo facilities are it.
			if offered[at[f].ID] {
				continue
			}
			offered[at[f].ID] = true
			if err := tx.Create(&models.FacilitiesPrograms{ProgramID: program.ID, FacilityID: at[f].ID, ProgramOwner: &owner}).Error; err != nil {
				return fmt.Errorf("offer program %d at facility %d: %w", program.ID, at[f].ID, err)
			}
		}
		for _, c := range demo.classes {
			f := at[c.facility]
			if err := seedCostDemoClass(tx, program, c, f, residentsAt[f.ID], rooms[f.ID], instructors[f.ID], week, owner, adminEmail, today); err != nil {
				return err
			}
		}
		for _, c := range demo.costs {
			cost := models.ProgramCost{
				ProgramID:     program.ID,
				PricingMethod: models.PricingBulk,
				StartDate:     today.AddDate(0, 0, c.start),
				EndDate:       today.AddDate(0, 0, c.end),
			}
			if !c.statewide {
				facilityID := at[c.facility].ID
				cost.FacilityID = &facilityID
			}
			if c.seats > 0 {
				cost.PricingMethod = models.PricingPerSeat
				cost.SeatsPurchased, cost.PricePerSeatCents = &c.seats, &c.cents
			} else {
				cost.TotalAmountCents = &c.cents
			}
			if err := tx.Create(&cost).Error; err != nil {
				return fmt.Errorf("create a cost record of program %d: %w", program.ID, err)
			}
		}
	}
	return nil
}

// costDemoFacilities is the two facilities with the most residents, or the
// one facility twice.
func costDemoFacilities(facilities []models.Facility, residents []devUser) [2]models.Facility {
	count := make(map[uint]int)
	for _, r := range residents {
		count[r.FacilityID]++
	}
	byResidents := slices.Clone(facilities)
	slices.SortStableFunc(byResidents, func(a, b models.Facility) int { return count[b.ID] - count[a.ID] })
	if len(byResidents) == 1 {
		return [2]models.Facility{byResidents[0], byResidents[0]}
	}
	return [2]models.Facility{byResidents[0], byResidents[1]}
}

// seedCostDemoClass adds a cost demo class at facility, with its sessions,
// enrollments and completions. It meets in a slot booked in week with one of
// instructors.
func seedCostDemoClass(tx *gorm.DB, program models.Program, demo costDemoClass, facility models.Facility, residents []devUser, rooms []models.Room, instructors []uint, week *sampleWeek, owner, adminEmail string, today time.Time) error {
	loc, err := time.LoadLocation(facility.Timezone)
	if err != nil {
		return fmt.Errorf("read the time zone of facility %d: %w", facility.ID, err)
	}
	creditHours := int64(10)
	class := models.ProgramClass{
		Name:        program.Name,
		Description: models.NilIfBlank(program.Description),
		CreditHours: &creditHours,
		FacilityID:  facility.ID,
		ProgramID:   program.ID,
	}
	if err := tx.Create(&class).Error; err != nil {
		return fmt.Errorf("create class for program %d: %w", program.ID, err)
	}
	slot, err := week.book(rooms, instructors)
	if err != nil {
		return fmt.Errorf("schedule the cohort of class %d: %w", class.ID, err)
	}
	start, end := today.AddDate(0, 0, demo.start), today.AddDate(0, 0, demo.end)
	// The cohort runs at its slot's hour, at the facility, on those dates.
	meets := func(day time.Time) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), slot.hour, 0, 0, 0, loc)
	}
	endDt := meets(end)
	cohort := models.ProgramClassCohort{
		ClassID:     class.ID,
		Capacity:    demo.capacity,
		Description: program.Description,
		Status:      demo.status,
		StartDt:     meets(start),
		EndDt:       &endDt,
		CreditHours: class.CreditHours,
		FacilityID:  facility.ID,
		ProgramID:   program.ID,
	}
	if err := tx.Create(&cohort).Error; err != nil {
		return fmt.Errorf("create cohort for class %d: %w", class.ID, err)
	}
	cohort.ClassName = class.Name
	if err := seedSessions(tx, cohort, slot); err != nil {
		return err
	}
	if demo.status == models.Completed {
		// The class history says when a class was completed. Postgres writes
		// it when a class is changed, and this one was made Completed.
		history := models.ProgramClassesHistory{
			ParentRefID:  cohort.ID,
			NameTable:    models.TableNameCohort,
			BeforeUpdate: json.RawMessage(`{"status":"Active"}`),
			AfterUpdate:  json.RawMessage(`{"status":"Completed"}`),
			CreatedAt:    end.Add(18 * time.Hour),
		}
		if err := tx.Create(&history).Error; err != nil {
			return fmt.Errorf("create the history of cohort %d: %w", cohort.ID, err)
		}
	}

	ranThrough := today
	if end.Before(today) {
		ranThrough = end
	}
	ran := int(ranThrough.Sub(start).Hours() / 24)
	enrolledAt := start.Add(15 * time.Hour)
	for i, r := range residents[:min(demo.residents, len(residents))] {
		enrollment := models.ProgramClassEnrollment{UserID: r.ID, CohortID: cohort.ID, EnrollmentStatus: models.Enrolled, EnrolledAt: &enrolledAt}
		switch {
		case i < demo.completed:
			endedAt := end.Add(18 * time.Hour)
			enrollment.EnrollmentStatus, enrollment.EnrollmentEndedAt = models.EnrollmentCompleted, &endedAt
		case i < demo.completed+demo.dropped:
			endedAt := start.AddDate(0, 0, ran/2).Add(15 * time.Hour)
			enrollment.EnrollmentStatus, enrollment.EnrollmentEndedAt = models.EnrollmentIncompleteDropped, &endedAt
		}
		if err := tx.Create(&enrollment).Error; err != nil {
			return fmt.Errorf("enroll user %d in cohort %d: %w", r.ID, cohort.ID, err)
		}
		if enrollment.EnrollmentStatus == models.EnrollmentCompleted {
			if err := seedCompletion(tx, r.ID, cohort, facility.Name, owner, adminEmail, start, *enrollment.EnrollmentEndedAt); err != nil {
				return err
			}
		}
	}
	return nil
}
