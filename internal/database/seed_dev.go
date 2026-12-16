package database

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	log "github.com/sirupsen/logrus"
	"github.com/teambition/rrule-go"
	"gorm.io/gorm"
)

// SeedDev fills a local database with sample Programs data for core's
// institutions, admins and residents: rooms, 7 programs offered at every
// institution, their classes and weekly sessions, each cohort taught by one of
// the institution's admins, and each resident's enrollments, completions and
// attendance, then the cost demo (see costDemos). It moved from core's dev
// seeder (`make seed`), which runs it after adding core's facilities and
// users. A failed run adds nothing.
func (db *DB) SeedDev(ctx context.Context) error {
	if err := seedDev(ctx, db.DB, time.Now()); err != nil {
		return err
	}
	log.Info("Seeded the sample Programs data")
	return nil
}

// sampleProgram is a program the sample data can offer.
type sampleProgram struct {
	name        string
	programType models.ProgType
	description string
}

var samplePrograms = []sampleProgram{
	{"Anger Management", models.Therapeutic, "Techniques to control and express anger constructively."},
	{"Substance Abuse Treatment", models.MentalHealth, "Support and strategies for overcoming addiction."},
	{"AA/NA", models.MentalHealth, "Peer support groups for alcohol and drug recovery."},
	{"Thinking for a Change", models.LifeSkills, "Cognitive-based program for decision-making and behavior change."},
	{"A New Freedom", models.LifeSkills, "Life skills and personal growth program for better choices."},
	{"Dog Training", models.Vocational, "Hands-on program teaching dog training and care skills."},
	{"A New Path", models.Therapeutic, "Therapeutic program focused on personal healing and growth."},
	{"GED/Hi-SET", models.Educational, "Education program to earn a high school equivalency diploma."},
	{"Parenting", models.LifeSkills, "Guidance and skills for effective parenting strategies."},
	{"Employment", models.Vocational, "Job readiness, resume building, and interview preparation."},
	{"Life Skills", models.LifeSkills, "Essential skills for daily living and self-sufficiency."},
	{"Health and Wellness", models.MentalHealth, "Education on physical and mental well-being practices."},
	{"Financial Literacy", models.Educational, "Budgeting, saving, and money management fundamentals."},
	{"Computer Skills", models.Educational, "Basic to advanced computer literacy and digital skills."},
}

var (
	sampleRoomNames     = []string{"Room A", "Room B", "Classroom 1", "Classroom 2", "Computer Lab", "Library", "Auditorium", "Conference Room"}
	sampleProgramOwners = []string{"Maria Lopez", "James Carter", "Aisha Brown", "Daniel Kim", "Grace Okafor", "Tom Nguyen"}
	sampleFundingTypes  = []models.FundingType{models.EduGrants, models.FederalGrants, models.InmateWelfare, models.NonProfitOrgs, models.Other, models.StateGrants}
	sampleCreditTypes   = []models.CreditType{models.Completion, models.EarnedTime, models.Education, models.Participation}
	sampleCreditHours   = []int64{5, 10, 15, 20}
	sampleCapacities    = []int64{15, 25, 30, 35, 40, 45}
	// An enrollment in a class that has started ends early with one of these.
	sampleDroppedStatuses = []models.ProgramEnrollmentStatus{
		models.EnrollmentIncompleteWithdrawn,
		models.EnrollmentIncompleteDropped,
	}
	// An enrollment in a class that has ended has one of these, Completed
	// most often.
	sampleFinishedStatuses = []models.ProgramEnrollmentStatus{
		models.EnrollmentCompleted,
		models.EnrollmentCompleted,
		models.EnrollmentCompleted,
		models.EnrollmentIncompleteWithdrawn,
		models.EnrollmentIncompleteDropped,
		models.EnrollmentIncompleteFailedToComplete,
		models.EnrollmentIncompleteTransferred,
	}
	// Most residents are present at most sessions. A struggling one is
	// mostly absent without excuse, which makes the class an attendance
	// concern.
	sampleAttendance           = []models.Attendance{models.Present, models.Present, models.Present, models.Present, models.Present, models.Present, models.Present, models.Present, models.Absent_Excused, models.Absent_Unexcused}
	sampleStrugglingAttendance = []models.Attendance{models.Present, models.Present, models.Absent_Excused, models.Absent_Unexcused, models.Absent_Unexcused, models.Absent_Unexcused}
	// Each cohort a class gets takes the next of these, so every status shows.
	sampleCohortStatuses = []models.ClassStatus{models.Completed, models.Active, models.Scheduled}
)

// devUser is a core user the sample data is for.
type devUser struct {
	ID         uint
	FacilityID uint
}

// seedDev adds the sample data in one transaction, so a failed run adds
// nothing.
func seedDev(ctx context.Context, db *gorm.DB, now time.Time) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Programs, classes and rooms belong to institutions only.
		var facilities []models.Facility
		if err := tx.Where("location_type = ?", users.Institution).Order("id").Find(&facilities).Error; err != nil {
			return fmt.Errorf("find facilities: %w", err)
		}
		var residents []devUser
		if err := tx.Table("users").Select("id, facility_id").Where("role = ? AND deleted_at IS NULL", users.Student).Scan(&residents).Error; err != nil {
			return fmt.Errorf("find residents: %w", err)
		}
		if len(facilities) == 0 || len(residents) == 0 {
			return errors.New("no institutions or residents: run core's seeder first")
		}
		// An instructor is an active admin at the class's facility, the same
		// people the class form offers.
		var admins []devUser
		if err := tx.Table("users").Select("id, facility_id").
			Where("role IN ? AND deleted_at IS NULL AND deactivated_at IS NULL", []users.Role{users.FacilityAdmin, users.DepartmentAdmin}).
			Order("id").Scan(&admins).Error; err != nil {
			return fmt.Errorf("find instructors: %w", err)
		}
		instructors := make(map[uint][]uint, len(facilities))
		for _, a := range admins {
			instructors[a.FacilityID] = append(instructors[a.FacilityID], a.ID)
		}
		for _, f := range facilities {
			if len(instructors[f.ID]) == 0 {
				return fmt.Errorf("no admin at %s to teach its classes: run core's seeder first", f.Name)
			}
		}
		var batchUserID uint
		if err := tx.Table("users").Select("id").Where("username = ?", "system_batch").Limit(1).Scan(&batchUserID).Error; err != nil {
			return fmt.Errorf("find the system_batch user: %w", err)
		}
		if batchUserID != 0 {
			tx = tx.WithContext(identity.NewContext(ctx, &identity.Claims{UserID: batchUserID}))
		}
		// class_completions.admin_email is required and every certificate
		// screen shows it, so use a real admin's.
		adminEmail := "admin@unlocked.test"
		var firstAdminEmail string
		if err := tx.Table("users").Select("email").Where("role IN ? AND deleted_at IS NULL", users.AdminRoles).Order("id").Limit(1).Scan(&firstAdminEmail).Error; err != nil {
			return fmt.Errorf("find an admin: %w", err)
		}
		if firstAdminEmail != "" {
			adminEmail = firstAdminEmail
		}

		// The sample classes and the cost demo book their slots in one week.
		week := newSampleWeek()
		cohorts, err := seedClasses(tx, facilities, instructors, week, now)
		if err != nil {
			return err
		}
		var cohortIDs []uint
		for _, c := range cohorts {
			cohortIDs = append(cohortIDs, c.ID)
		}
		var events []models.ProgramClassEvent
		if err := tx.Where("cohort_id IN ?", cohortIDs).Find(&events).Error; err != nil {
			return fmt.Errorf("find sessions: %w", err)
		}
		eventsByCohort := make(map[uint][]models.ProgramClassEvent, len(cohorts))
		for _, e := range events {
			eventsByCohort[e.CohortID] = append(eventsByCohort[e.CohortID], e)
		}
		// About a third of the active cohorts have no attendance taken at
		// their latest session, so missing attendance shows.
		attendanceTakenUntil := make(map[uint]time.Time, len(cohorts))
		for _, c := range cohorts {
			attendanceTakenUntil[c.ID] = now
			if c.Status == models.Active && rand.Intn(3) == 0 {
				attendanceTakenUntil[c.ID] = latestSession(eventsByCohort[c.ID], now)
			}
		}
		facilityNames := make(map[uint]string, len(facilities))
		for _, f := range facilities {
			facilityNames[f.ID] = f.Name
		}
		for _, user := range residents {
			enrollments, err := seedEnrollments(tx, user, cohorts, facilityNames[user.FacilityID], adminEmail, now)
			if err != nil {
				return err
			}
			for _, e := range enrollments {
				if err := seedAttendance(tx, e, eventsByCohort[e.CohortID], attendanceTakenUntil[e.CohortID]); err != nil {
					return err
				}
			}
		}
		return seedCostDemo(tx, facilities, residents, instructors, week, adminEmail, now)
	})
}

// seedClasses adds the rooms, then 7 different programs offered at every
// institution, each with a program type, a credit type and up to 3 classes per
// institution, 1 to 3 cohorts per class, and the cohorts' weekly sessions. The
// cohorts are Completed, Active and Scheduled in turn. instructors is each
// institution's admins, and week the slots already booked.
func seedClasses(tx *gorm.DB, facilities []models.Facility, instructors map[uint][]uint, week *sampleWeek, now time.Time) ([]models.ProgramClassCohort, error) {
	rooms := make(map[uint][]models.Room, len(facilities))
	for _, f := range facilities {
		for _, name := range sampleRoomNames {
			rooms[f.ID] = append(rooms[f.ID], models.Room{FacilityID: f.ID, Name: name})
		}
		if err := tx.Create(rooms[f.ID]).Error; err != nil {
			return nil, fmt.Errorf("create rooms for facility %d: %w", f.ID, err)
		}
	}
	var cohorts []models.ProgramClassCohort
	for _, i := range rand.Perm(len(samplePrograms))[:7] {
		sample := samplePrograms[i]
		program := models.Program{
			Name:        sample.name,
			Description: sample.description,
			FundingType: sampleFundingTypes[rand.Intn(len(sampleFundingTypes))],
			IsActive:    true,
		}
		if err := tx.Create(&program).Error; err != nil {
			return nil, fmt.Errorf("create program %s: %w", program.Name, err)
		}
		programType := models.ProgramType{ProgramType: sample.programType, ProgramID: program.ID}
		if err := tx.Create(&programType).Error; err != nil {
			return nil, fmt.Errorf("create program type for program %d: %w", program.ID, err)
		}
		creditType := models.ProgramCreditType{CreditType: sampleCreditTypes[rand.Intn(len(sampleCreditTypes))], ProgramID: program.ID}
		if err := tx.Create(&creditType).Error; err != nil {
			return nil, fmt.Errorf("create credit type for program %d: %w", program.ID, err)
		}
		for _, f := range facilities {
			offered := models.FacilitiesPrograms{
				ProgramID:    program.ID,
				FacilityID:   f.ID,
				ProgramOwner: models.StringPtr(sampleProgramOwners[rand.Intn(len(sampleProgramOwners))]),
			}
			if err := tx.Create(&offered).Error; err != nil {
				return nil, fmt.Errorf("offer program %d at facility %d: %w", program.ID, f.ID, err)
			}
			for range rand.Intn(4) {
				classCohorts, err := seedClass(tx, program, sample, f, rooms[f.ID], instructors[f.ID], week, len(cohorts), now)
				if err != nil {
					return nil, err
				}
				cohorts = append(cohorts, classCohorts...)
			}
		}
	}
	return cohorts, nil
}

// seedClass adds one class of program at a facility, with 1 to 3 cohorts and
// their sessions, each taught by one of the instructors. The first cohort
// takes the status after the one the cohortsSoFar-th cohort took. A third of
// the classes get their own credit type, so both the inherited and the
// overriding credit type show up.
func seedClass(tx *gorm.DB, program models.Program, sample sampleProgram, facility models.Facility, rooms []models.Room, instructors []uint, week *sampleWeek, cohortsSoFar int, now time.Time) ([]models.ProgramClassCohort, error) {
	facilityID := facility.ID
	loc, err := time.LoadLocation(facility.Timezone)
	if err != nil {
		return nil, fmt.Errorf("read the time zone of facility %d: %w", facilityID, err)
	}
	class := models.ProgramClass{
		Name:        program.Name,
		Description: models.NilIfBlank(sample.description),
		CreditHours: &sampleCreditHours[rand.Intn(len(sampleCreditHours))],
		FacilityID:  facilityID,
		ProgramID:   program.ID,
	}
	if err := tx.Create(&class).Error; err != nil {
		return nil, fmt.Errorf("create class for program %d: %w", program.ID, err)
	}
	if rand.Intn(3) == 0 {
		own := models.ProgramClassCreditType{ClassID: class.ID, CreditType: sampleCreditTypes[rand.Intn(len(sampleCreditTypes))]}
		if err := tx.Create(&own).Error; err != nil {
			return nil, fmt.Errorf("create credit type for class %d: %w", class.ID, err)
		}
	}
	var cohorts []models.ProgramClassCohort
	for c := range rand.Intn(3) + 1 {
		status := sampleCohortStatuses[(cohortsSoFar+c)%len(sampleCohortStatuses)]
		slot, err := week.book(rooms, instructors)
		if err != nil {
			return nil, fmt.Errorf("schedule a cohort of class %d: %w", class.ID, err)
		}
		startDay, endDay := cohortDates(status, c, now)
		startDt, endDt := slot.at(startDay, loc), slot.at(endDay, loc)
		cohort := models.ProgramClassCohort{
			ClassID:     class.ID,
			Capacity:    sampleCapacities[rand.Intn(len(sampleCapacities))],
			Description: sample.description,
			Status:      status,
			StartDt:     startDt,
			EndDt:       &endDt,
			CreditHours: class.CreditHours,
			FacilityID:  facilityID,
			ProgramID:   program.ID,
		}
		if err := tx.Create(&cohort).Error; err != nil {
			return nil, fmt.Errorf("create cohort for class %d: %w", class.ID, err)
		}
		// ClassName is read-only in the table; it carries the name to the
		// completions.
		cohort.ClassName = class.Name
		if err := seedSessions(tx, cohort, slot); err != nil {
			return nil, err
		}
		cohorts = append(cohorts, cohort)
	}
	return cohorts, nil
}

// cohortDates is when a class's c-th cohort with this status runs. A Completed
// one ended weeks ago, an Active one started weeks ago and runs for weeks
// more, and a Scheduled one starts two weeks or more from now.
func cohortDates(status models.ClassStatus, c int, now time.Time) (time.Time, time.Time) {
	switch status {
	case models.Completed:
		start := now.AddDate(0, 0, -7*(10+rand.Intn(3)))
		return start, start.AddDate(0, 0, 20+5*rand.Intn(4))
	case models.Active:
		return now.AddDate(0, 0, -7*(2+rand.Intn(5))), now.AddDate(0, 0, 7*(3+rand.Intn(4)))
	default:
		start := now.AddDate(0, 0, 14+7*c)
		return start, start.AddDate(0, 0, 20+5*rand.Intn(4))
	}
}

// sampleSlot is when and where a cohort meets each week, and who teaches it.
type sampleSlot struct {
	days         []rrule.Weekday
	hour         int
	roomID       uint
	instructorID uint
}

// at is day's date at the slot's hour in loc.
func (s sampleSlot) at(day time.Time, loc *time.Location) time.Time {
	d := day.In(loc)
	return time.Date(d.Year(), d.Month(), d.Day(), s.hour, 0, 0, 0, loc)
}

// sampleWeek books weekly slots so that no room and no instructor has two
// cohorts at the same hour on the same weekday, whatever their dates.
type sampleWeek struct {
	rooms       map[sampleBooking]bool
	instructors map[sampleBooking]bool
}

// sampleBooking is a room or an instructor at an hour on a weekday.
type sampleBooking struct {
	id   uint
	day  rrule.Weekday
	hour int
}

func newSampleWeek() *sampleWeek {
	return &sampleWeek{rooms: map[sampleBooking]bool{}, instructors: map[sampleBooking]bool{}}
}

// Classes meet for an hour, starting between 8am and 3pm, on any weekday.
var (
	sampleHours    = []int{8, 9, 10, 11, 12, 13, 14, 15}
	sampleWeekdays = []rrule.Weekday{rrule.MO, rrule.TU, rrule.WE, rrule.TH, rrule.FR, rrule.SA, rrule.SU}
)

// book finds a slot on 1 to 3 different weekdays, at one hour, in one of rooms
// with one of instructors, where neither the room nor the instructor is
// booked, and books it.
func (w *sampleWeek) book(rooms []models.Room, instructors []uint) (sampleSlot, error) {
	for range 200 {
		days := slices.Clone(sampleWeekdays)
		// Different weekdays: the same one twice would make the rule repeat
		// each session, and the attendance with it.
		rand.Shuffle(len(days), func(i, j int) { days[i], days[j] = days[j], days[i] })
		slot := sampleSlot{
			days:         days[:rand.Intn(3)+1],
			hour:         sampleHours[rand.Intn(len(sampleHours))],
			roomID:       rooms[rand.Intn(len(rooms))].ID,
			instructorID: instructors[rand.Intn(len(instructors))],
		}
		free := true
		for _, d := range slot.days {
			if w.rooms[sampleBooking{slot.roomID, d, slot.hour}] || w.instructors[sampleBooking{slot.instructorID, d, slot.hour}] {
				free = false
				break
			}
		}
		if !free {
			continue
		}
		for _, d := range slot.days {
			w.rooms[sampleBooking{slot.roomID, d, slot.hour}] = true
			w.instructors[sampleBooking{slot.instructorID, d, slot.hour}] = true
		}
		return slot, nil
	}
	// Random picks can miss the last free hours, so try each one, on a single
	// weekday, before giving up.
	for _, hour := range sampleHours {
		for _, day := range sampleWeekdays {
			for _, room := range rooms {
				for _, instructorID := range instructors {
					r, i := sampleBooking{room.ID, day, hour}, sampleBooking{instructorID, day, hour}
					if w.rooms[r] || w.instructors[i] {
						continue
					}
					w.rooms[r], w.instructors[i] = true, true
					return sampleSlot{days: []rrule.Weekday{day}, hour: hour, roomID: room.ID, instructorID: instructorID}, nil
				}
			}
		}
	}
	return sampleSlot{}, errors.New("no free hour for a room and an instructor")
}

// seedSessions adds a cohort's weekly sessions in its slot.
func seedSessions(tx *gorm.DB, cohort models.ProgramClassCohort, slot sampleSlot) error {
	rule, err := rrule.NewRRule(rrule.ROption{
		Freq:      rrule.WEEKLY,
		Dtstart:   cohort.StartDt,
		Until:     *cohort.EndDt,
		Byweekday: slot.days,
	})
	if err != nil {
		return fmt.Errorf("make the schedule for cohort %d: %w", cohort.ID, err)
	}
	event := models.ProgramClassEvent{
		CohortID:       cohort.ID,
		RecurrenceRule: rule.String(),
		RoomID:         &slot.roomID,
		InstructorID:   &slot.instructorID,
		Duration:       "1h0m0s",
	}
	if err := tx.Create(&event).Error; err != nil {
		return fmt.Errorf("create sessions for cohort %d: %w", cohort.ID, err)
	}
	return nil
}

// seedEnrollments enrolls a resident in 2 to 4 cohorts of different classes
// at their facility, with a status that fits the cohort's: Enrolled in a
// Scheduled one, mostly Enrolled in an Active one, and mostly Completed in a
// Completed one. A completed enrollment gets its completion record.
func seedEnrollments(tx *gorm.DB, user devUser, cohorts []models.ProgramClassCohort, facilityName, adminEmail string, now time.Time) ([]models.ProgramClassEnrollment, error) {
	var available []models.ProgramClassCohort
	for _, c := range cohorts {
		if c.FacilityID == user.FacilityID {
			available = append(available, c)
		}
	}
	rand.Shuffle(len(available), func(i, j int) { available[i], available[j] = available[j], available[i] })
	want := rand.Intn(3) + 2
	seenClasses := make(map[uint]bool)
	var enrollments []models.ProgramClassEnrollment
	for _, cohort := range available {
		if len(seenClasses) == want {
			break
		}
		if seenClasses[cohort.ClassID] {
			continue
		}
		seenClasses[cohort.ClassID] = true

		// The enrollment's create hook sets its class from the cohort.
		enrollment := models.ProgramClassEnrollment{UserID: user.ID, CohortID: cohort.ID, EnrollmentStatus: models.Enrolled}
		switch cohort.Status {
		case models.Active:
			enrollment.EnrolledAt = &cohort.StartDt
			if rand.Intn(5) == 0 {
				ended := cohort.StartDt.Add(now.Sub(cohort.StartDt) / 2)
				enrollment.EnrollmentStatus = sampleDroppedStatuses[rand.Intn(len(sampleDroppedStatuses))]
				enrollment.EnrollmentEndedAt = &ended
			}
		case models.Completed:
			enrollment.EnrolledAt = &cohort.StartDt
			enrollment.EnrollmentStatus = sampleFinishedStatuses[rand.Intn(len(sampleFinishedStatuses))]
			ended := *cohort.EndDt
			if enrollment.EnrollmentStatus != models.EnrollmentCompleted {
				ended = cohort.StartDt.Add(cohort.EndDt.Sub(cohort.StartDt) / 2)
			}
			enrollment.EnrollmentEndedAt = &ended
		}
		if err := tx.Create(&enrollment).Error; err != nil {
			return nil, fmt.Errorf("enroll user %d in cohort %d: %w", user.ID, cohort.ID, err)
		}
		enrollments = append(enrollments, enrollment)
		if enrollment.EnrollmentStatus != models.EnrollmentCompleted {
			continue
		}
		owner := sampleProgramOwners[rand.Intn(len(sampleProgramOwners))]
		if err := seedCompletion(tx, user.ID, cohort, facilityName, owner, adminEmail, *enrollment.EnrolledAt, time.Time{}); err != nil {
			return nil, err
		}
	}
	return enrollments, nil
}

// seedCompletion records that the user completed cohort at completedAt, or
// now when it's zero, with the class's credit type.
func seedCompletion(tx *gorm.DB, userID uint, cohort models.ProgramClassCohort, facilityName, programOwner, adminEmail string, enrolledOn, completedAt time.Time) error {
	creditType, err := classCreditType(tx, cohort.ClassID, cohort.ProgramID)
	if err != nil {
		return err
	}
	completion := models.ClassCompletion{
		UserID:        userID,
		CohortID:      &cohort.ID,
		ClassID:       &cohort.ClassID,
		ProgramID:     &cohort.ProgramID,
		ProgramName:   cohort.ClassName,
		FacilityName:  facilityName,
		ProgramOwner:  programOwner,
		ClassName:     cohort.ClassName,
		CreditType:    string(creditType),
		AdminEmail:    adminEmail,
		CohortStartDt: cohort.StartDt,
		EnrolledOnDt:  enrolledOn,
	}
	completion.CreatedAt = completedAt
	if err := tx.Create(&completion).Error; err != nil {
		return fmt.Errorf("create completion for user %d in cohort %d: %w", userID, cohort.ID, err)
	}
	return nil
}

// classCreditType is the class's own credit type, else its program's, else
// Completion: the rule a real completion follows.
func classCreditType(tx *gorm.DB, classID, programID uint) (models.CreditType, error) {
	var own []models.CreditType
	if err := tx.Model(&models.ProgramClassCreditType{}).Where("class_id = ?", classID).Limit(1).Pluck("credit_type", &own).Error; err != nil {
		return "", fmt.Errorf("find the credit type of class %d: %w", classID, err)
	}
	if len(own) > 0 {
		return own[0], nil
	}
	var inherited []models.CreditType
	if err := tx.Model(&models.ProgramCreditType{}).Where("program_id = ?", programID).Limit(1).Pluck("credit_type", &inherited).Error; err != nil {
		return "", fmt.Errorf("find the credit type of program %d: %w", programID, err)
	}
	if len(inherited) > 0 {
		return inherited[0], nil
	}
	return models.Completion, nil
}

// latestSession is when the last of these events' sessions before now was.
func latestSession(events []models.ProgramClassEvent, now time.Time) time.Time {
	var latest time.Time
	for _, event := range events {
		rule, err := rrule.StrToRRule(event.RecurrenceRule)
		if err != nil {
			continue
		}
		if last := rule.Before(now, false); last.After(latest) {
			latest = last
		}
	}
	return latest
}

// seedAttendance records a resident at every session of their cohort held
// while they were enrolled, before until. One enrollment in four is a
// struggling resident's, mostly absent without excuse.
func seedAttendance(tx *gorm.DB, enrollment models.ProgramClassEnrollment, events []models.ProgramClassEvent, until time.Time) error {
	if enrollment.EnrolledAt == nil {
		return nil
	}
	if enrollment.EnrollmentEndedAt != nil && enrollment.EnrollmentEndedAt.Before(until) {
		until = *enrollment.EnrollmentEndedAt
	}
	statuses := sampleAttendance
	if rand.Intn(4) == 0 {
		statuses = sampleStrugglingAttendance
	}
	var attendance []models.ProgramClassEventAttendance
	for _, event := range events {
		rule, err := rrule.StrToRRule(event.RecurrenceRule)
		if err != nil {
			return fmt.Errorf("read the schedule of event %d: %w", event.ID, err)
		}
		for _, session := range rule.Between(*enrollment.EnrolledAt, until, true) {
			if !session.Before(until) {
				continue
			}
			attendance = append(attendance, models.ProgramClassEventAttendance{
				EventID:          event.ID,
				UserID:           enrollment.UserID,
				Date:             session.Format("2006-01-02"),
				AttendanceStatus: statuses[rand.Intn(len(statuses))],
			})
		}
	}
	if len(attendance) == 0 {
		return nil
	}
	if err := tx.CreateInBatches(attendance, 500).Error; err != nil {
		return fmt.Errorf("record attendance for user %d: %w", enrollment.UserID, err)
	}
	return nil
}
