package database

import (
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/UnlockedLabs/unlocked-programs/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teambition/rrule-go"
)

// The sample data is for core's residents only, each at their own
// institution, and every row points at rows that exist. Classes are
// Completed, Active and Scheduled, each cohort is taught by an active admin
// at its institution, no room or instructor is booked twice in the same weekly
// slot, and attendance is only for sessions held while the resident was
// enrolled.
func TestSeedDev(t *testing.T) {
	db := testutil.NewDB(t)
	count := func(model any) int64 {
		t.Helper()
		var n int64
		require.NoError(t, db.Model(model).Count(&n).Error)
		return n
	}

	require.ErrorContains(t, seedDev(t.Context(), db, time.Now()), "run core's seeder first")

	facilities := []models.Facility{{Name: "BCF", Timezone: "America/New_York"}, {Name: "Potosi", Timezone: "America/Chicago"}}
	require.NoError(t, db.Create(&facilities).Error)
	office := models.Facility{Name: "Central Office", Timezone: "America/Chicago", LocationType: users.Admin}
	require.NoError(t, db.Create(&office).Error)
	people := []models.User{
		{Username: "admin", Email: "admin@x", Role: users.SystemAdmin, FacilityID: facilities[0].ID},
		{Username: "jdoe", Email: "jdoe@x", Role: users.Student, FacilityID: facilities[0].ID},
		{Username: "asmith", Email: "asmith@x", Role: users.Student, FacilityID: facilities[1].ID},
		{Username: "gone", Email: "gone@x", Role: users.Student, FacilityID: facilities[1].ID},
		{Username: "system_batch", Email: "batch@x", Role: users.SystemAdmin, FacilityID: facilities[0].ID},
	}
	require.NoError(t, db.Create(&people).Error)
	require.NoError(t, db.Delete(&people[3]).Error)
	residentFacility := map[uint]uint{people[1].ID: facilities[0].ID, people[2].ID: facilities[1].ID}
	batchUserID := people[4].ID

	require.ErrorContains(t, seedDev(t.Context(), db, time.Now()), "no admin at BCF")
	gone := time.Now()
	// Two instructors at each institution, as core's seeder has at least that
	// many: one instructor's 56 weekly hours can be fewer than the classes
	// ask for.
	admins := []models.User{
		{Username: "bcfteach", Email: "bcfteach@x", Role: users.FacilityAdmin, FacilityID: facilities[0].ID},
		{Username: "bcfteach2", Email: "bcfteach2@x", Role: users.FacilityAdmin, FacilityID: facilities[0].ID},
		{Username: "potositeach", Email: "potositeach@x", Role: users.FacilityAdmin, FacilityID: facilities[1].ID},
		{Username: "potositeach2", Email: "potositeach2@x", Role: users.FacilityAdmin, FacilityID: facilities[1].ID},
		{Username: "potosiold", Email: "potosiold@x", Role: users.FacilityAdmin, FacilityID: facilities[1].ID, DeactivatedAt: &gone},
		{Username: "officeadmin", Email: "officeadmin@x", Role: users.FacilityAdmin, FacilityID: office.ID},
	}
	require.NoError(t, db.Create(&admins).Error)
	teachesAt := map[uint]uint{admins[0].ID: facilities[0].ID, admins[1].ID: facilities[0].ID, admins[2].ID: facilities[1].ID, admins[3].ID: facilities[1].ID}

	// A failure partway through adds nothing.
	require.NoError(t, db.Migrator().RenameTable("program_class_events", "events_away"))
	require.Error(t, seedDev(t.Context(), db, time.Now()))
	assert.Zero(t, count(&models.Room{}), "a failed run adds nothing")
	assert.Zero(t, count(&models.Program{}), "a failed run adds nothing")
	require.NoError(t, db.Migrator().RenameTable("events_away", "program_class_events"))

	now := time.Now()
	require.NoError(t, seedDev(t.Context(), db, now))

	assert.Equal(t, int64(16), count(&models.Room{}), "8 rooms per institution")
	var programs []models.Program
	require.NoError(t, db.Find(&programs).Error)
	assert.Len(t, programs, 7)
	names := map[string]bool{}
	for _, p := range programs {
		assert.False(t, names[p.Name], "program %q once", p.Name)
		names[p.Name] = true
		require.NotNil(t, p.CreateUserID)
		assert.Equal(t, batchUserID, *p.CreateUserID, "made by system_batch")
	}
	assert.Equal(t, int64(14), count(&models.FacilitiesPrograms{}), "every program at every institution")

	var cohorts []models.ProgramClassCohort
	require.NoError(t, db.Find(&cohorts).Error)
	cohortsByID := make(map[uint]models.ProgramClassCohort, len(cohorts))
	statuses := map[models.ClassStatus]int{}
	for _, c := range cohorts {
		cohortsByID[c.ID] = c
		statuses[c.Status]++
		require.NotNil(t, c.EndDt)
		assert.True(t, c.EndDt.After(c.StartDt), "cohort %d ends after it starts", c.ID)
		switch c.Status {
		case models.Completed:
			assert.True(t, c.EndDt.Before(now), "completed cohort %d has ended", c.ID)
		case models.Active:
			assert.True(t, c.StartDt.Before(now) && c.EndDt.After(now), "active cohort %d is running", c.ID)
		case models.Scheduled:
			assert.True(t, c.StartDt.After(now), "scheduled cohort %d hasn't started", c.ID)
		default:
			t.Errorf("cohort %d is %s", c.ID, c.Status)
		}
		var class models.ProgramClass
		require.NoError(t, db.First(&class, c.ClassID).Error)
		assert.Equal(t, c.FacilityID, class.FacilityID, "cohort %d is at its class's facility", c.ID)
		require.NotNil(t, c.CreditHours, "cohort %d has credit hours", c.ID)
		assert.Equal(t, *class.CreditHours, *c.CreditHours, "cohort %d has its class's credit hours", c.ID)
		assert.NotEqual(t, office.ID, c.FacilityID, "cohort %d is at an institution", c.ID)
	}
	if len(cohorts) >= 3 {
		assert.Len(t, statuses, 3, "cohorts are Completed, Active and Scheduled in turn")
	}

	var enrollments []models.ProgramClassEnrollment
	require.NoError(t, db.Find(&enrollments).Error)
	classesPerUser := map[uint]map[uint]bool{}
	completed := 0
	for _, e := range enrollments {
		facilityID, isResident := residentFacility[e.UserID]
		require.True(t, isResident, "enrollment %d is for a resident", e.ID)
		cohort := cohortsByID[e.CohortID]
		assert.Equal(t, facilityID, cohort.FacilityID, "enrollment %d is at the resident's facility", e.ID)
		assert.Equal(t, cohort.ClassID, e.ClassID, "enrollment %d has its cohort's class", e.ID)
		if classesPerUser[e.UserID] == nil {
			classesPerUser[e.UserID] = map[uint]bool{}
		}
		assert.False(t, classesPerUser[e.UserID][e.ClassID], "user %d is in class %d once", e.UserID, e.ClassID)
		classesPerUser[e.UserID][e.ClassID] = true
		if e.EnrollmentStatus == models.EnrollmentCompleted {
			completed++
		}
		switch cohort.Status {
		case models.Scheduled:
			assert.Equal(t, models.Enrolled, e.EnrollmentStatus, "enrollment %d in a class that hasn't started", e.ID)
			assert.Nil(t, e.EnrolledAt, "enrollment %d in a class that hasn't started", e.ID)
		case models.Active:
			require.NotNil(t, e.EnrolledAt)
			assert.Contains(t, []models.ProgramEnrollmentStatus{models.Enrolled, models.EnrollmentIncompleteWithdrawn, models.EnrollmentIncompleteDropped}, e.EnrollmentStatus)
			assert.Equal(t, e.EnrollmentStatus != models.Enrolled, e.EnrollmentEndedAt != nil, "enrollment %d has ended only if it isn't Enrolled", e.ID)
		case models.Completed:
			require.NotNil(t, e.EnrolledAt)
			assert.NotEqual(t, models.Enrolled, e.EnrollmentStatus, "enrollment %d in a class that has ended", e.ID)
			assert.NotNil(t, e.EnrollmentEndedAt, "enrollment %d in a class that has ended", e.ID)
		}
	}
	for userID, classes := range classesPerUser {
		assert.LessOrEqual(t, len(classes), 4, "user %d has at most 4 enrollments", userID)
	}

	var completions []models.ClassCompletion
	require.NoError(t, db.Find(&completions).Error)
	assert.Len(t, completions, completed, "one completion per completed enrollment")
	facilityNames := map[uint]string{facilities[0].ID: "BCF", facilities[1].ID: "Potosi"}
	for _, c := range completions {
		assert.Equal(t, "admin@x", c.AdminEmail)
		require.NotNil(t, c.CohortID)
		assert.Equal(t, cohortsByID[*c.CohortID].ClassID, *c.ClassID)
		assert.Equal(t, facilityNames[residentFacility[c.UserID]], c.FacilityName)
		assert.NotEmpty(t, c.ProgramName)
		// The class's own credit type, else its program's.
		var own, inherited []string
		require.NoError(t, db.Model(&models.ProgramClassCreditType{}).Where("class_id = ?", *c.ClassID).Pluck("credit_type", &own).Error)
		require.NoError(t, db.Model(&models.ProgramCreditType{}).Where("program_id = ?", *c.ProgramID).Pluck("credit_type", &inherited).Error)
		want := append(own, inherited...)[0]
		assert.Equal(t, want, c.CreditType)
	}

	var sessions []models.ProgramClassEvent
	require.NoError(t, db.Find(&sessions).Error)
	assert.Len(t, sessions, len(cohorts), "one weekly schedule per cohort")
	facilityZone := map[uint]string{facilities[0].ID: facilities[0].Timezone, facilities[1].ID: facilities[1].Timezone}
	type booking struct {
		id   uint
		day  rrule.Weekday
		hour int
	}
	roomBooked, instructorBooked := map[booking]bool{}, map[booking]bool{}
	for _, e := range sessions {
		cohort := cohortsByID[e.CohortID]
		require.NotNil(t, e.InstructorID, "cohort %d has an instructor", cohort.ID)
		assert.Equal(t, cohort.FacilityID, teachesAt[*e.InstructorID], "cohort %d is taught by an active admin at its facility", cohort.ID)
		require.NotNil(t, e.RoomID)
		var room models.Room
		require.NoError(t, db.First(&room, *e.RoomID).Error)
		assert.Equal(t, cohort.FacilityID, room.FacilityID, "cohort %d meets at its facility", cohort.ID)
		rule, err := rrule.StrToRRule(e.RecurrenceRule)
		require.NoError(t, err)
		loc, err := time.LoadLocation(facilityZone[cohort.FacilityID])
		require.NoError(t, err)
		start := rule.OrigOptions.Dtstart.In(loc)
		assert.Zero(t, start.Minute(), "cohort %d starts on the hour", cohort.ID)
		assert.True(t, start.Hour() >= 8 && start.Hour() <= 15, "cohort %d starts between 8am and 3pm, not %d", cohort.ID, start.Hour())
		for _, d := range rule.OrigOptions.Byweekday {
			r, i := booking{*e.RoomID, d, start.Hour()}, booking{*e.InstructorID, d, start.Hour()}
			assert.False(t, roomBooked[r], "room %d is booked once on %s at %d", *e.RoomID, d, start.Hour())
			assert.False(t, instructorBooked[i], "instructor %d is booked once on %s at %d", *e.InstructorID, d, start.Hour())
			roomBooked[r], instructorBooked[i] = true, true
		}
	}

	enrollmentOf := map[[2]uint]models.ProgramClassEnrollment{}
	for _, e := range enrollments {
		enrollmentOf[[2]uint{e.UserID, e.CohortID}] = e
	}
	var events []models.ProgramClassEvent
	require.NoError(t, db.Find(&events).Error)
	cohortOfEvent := map[uint]uint{}
	for _, e := range events {
		cohortOfEvent[e.ID] = e.CohortID
	}
	var attendance []models.ProgramClassEventAttendance
	require.NoError(t, db.Find(&attendance).Error)
	for _, a := range attendance {
		e, enrolled := enrollmentOf[[2]uint{a.UserID, cohortOfEvent[a.EventID]}]
		require.True(t, enrolled, "attendance %d is for a resident enrolled in the class", a.ID)
		// Sessions are dated in the facility's time zone.
		loc, err := time.LoadLocation(facilityZone[cohortsByID[e.CohortID].FacilityID])
		require.NoError(t, err)
		day := func(t time.Time) string { return t.In(loc).Format("2006-01-02") }
		assert.LessOrEqual(t, a.Date, day(now), "attendance %d is for a session already held", a.ID)
		require.NotNil(t, e.EnrolledAt)
		assert.GreaterOrEqual(t, a.Date, day(*e.EnrolledAt), "attendance %d is after the resident enrolled", a.ID)
		if e.EnrollmentEndedAt != nil {
			assert.LessOrEqual(t, a.Date, day(*e.EnrollmentEndedAt), "attendance %d is before the enrollment ended", a.ID)
		}
	}

}

// book finds the one free hour left in a full week, however unlikely a random
// pick is to land on it, and fails only once none is left.
func TestSampleWeekBooksTheLastFreeHour(t *testing.T) {
	rooms := []models.Room{{DatabaseFields: models.DatabaseFields{ID: 1}}}
	var instructors []uint
	for id := range uint(500) {
		instructors = append(instructors, id+1)
	}
	last := sampleBooking{id: 500, day: rrule.WE, hour: 15}
	week := newSampleWeek()
	for _, id := range instructors {
		for _, day := range sampleWeekdays {
			for _, hour := range sampleHours {
				if b := (sampleBooking{id, day, hour}); b != last {
					week.instructors[b] = true
				}
			}
		}
	}

	slot, err := week.book(rooms, instructors)
	require.NoError(t, err)
	assert.Equal(t, sampleSlot{days: []rrule.Weekday{rrule.WE}, hour: 15, roomID: 1, instructorID: 500}, slot)

	_, err = week.book(rooms, instructors)
	assert.ErrorContains(t, err, "no free hour")
}
