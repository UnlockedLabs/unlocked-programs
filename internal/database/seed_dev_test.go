package database

import (
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"github.com/UnlockedLabs/unlocked-programs/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The sample data is for core's residents only, each at their own
// institution, and every row points at rows that exist. Classes are
// Completed, Active and Scheduled, and attendance is only for sessions held
// while the resident was enrolled.
func TestSeedDev(t *testing.T) {
	db := testutil.NewDB(t)
	// The sample sessions have no instructor, which Postgres allows: the
	// model's not-null tag would make SQLite refuse them, so the table is
	// Postgres's.
	require.NoError(t, db.Migrator().DropTable(&models.ProgramClassEvent{}))
	require.NoError(t, db.Exec(`CREATE TABLE program_class_events (
		id INTEGER PRIMARY KEY, cohort_id INTEGER NOT NULL, duration TEXT NOT NULL, recurrence_rule TEXT NOT NULL,
		created_at DATETIME, updated_at DATETIME, deleted_at DATETIME, create_user_id INTEGER, update_user_id INTEGER,
		room_id INTEGER NOT NULL, instructor_id INTEGER, reason TEXT, is_cancelled BOOLEAN NOT NULL DEFAULT false)`).Error)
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
	// Sessions are dated in the cohort's time zone, which is now's.
	day := func(t time.Time) string { return t.In(now.Location()).Format("2006-01-02") }
	today := day(now)
	for _, a := range attendance {
		e, enrolled := enrollmentOf[[2]uint{a.UserID, cohortOfEvent[a.EventID]}]
		require.True(t, enrolled, "attendance %d is for a resident enrolled in the class", a.ID)
		assert.LessOrEqual(t, a.Date, today, "attendance %d is for a session already held", a.ID)
		require.NotNil(t, e.EnrolledAt)
		assert.GreaterOrEqual(t, a.Date, day(*e.EnrolledAt), "attendance %d is after the resident enrolled", a.ID)
		if e.EnrollmentEndedAt != nil {
			assert.LessOrEqual(t, a.Date, day(*e.EnrollmentEndedAt), "attendance %d is before the enrollment ended", a.ID)
		}
	}

}
