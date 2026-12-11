package database

import (
	"errors"
	"net/http"
	"time"

	"github.com/UnlockedLabs/unlocked-programs/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Cost records: what a facility, or the whole state, pays for a program over a
// period (EN-342). Nothing else reads program_costs, so cost never appears in
// a program's own answers, its exports or its reports.

// newCostNotFoundDBError is a 404 when what doesn't exist, and a plain read
// error for anything else (a dropped connection must not answer "not found").
func newCostNotFoundDBError(err error, what string) DBError {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return DBError{Status: http.StatusNotFound, Message: what + " not found", InternalErr: err}
	}
	return newGetRecordsDBError(err, what)
}

// GetProgramCost is cost record costID of program programID.
func (db *DB) GetProgramCost(programID, costID uint) (*models.ProgramCostView, error) {
	var cost models.ProgramCost
	if err := db.Where("program_id = ?", programID).First(&cost, costID).Error; err != nil {
		return nil, newCostNotFoundDBError(err, "program cost")
	}
	views, err := db.programCostViews(programID, []models.ProgramCost{cost})
	if err != nil {
		return nil, err
	}
	return &views[0], nil
}

// ListProgramCosts is a page of program programID's live cost records, newest
// first, and how many there are. With a facilityID, only that facility's.
func (db *DB) ListProgramCosts(programID uint, facilityID *uint, page, perPage int) ([]models.ProgramCostView, int64, error) {
	if _, err := db.programFundingType(programID); err != nil {
		return nil, 0, err
	}
	q := db.Model(&models.ProgramCost{}).Where("program_id = ?", programID)
	if facilityID != nil {
		q = q.Where("facility_id = ?", *facilityID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "program costs")
	}
	var costs []models.ProgramCost
	if err := q.Order("start_date DESC, id DESC").Offset((page - 1) * perPage).Limit(perPage).Find(&costs).Error; err != nil {
		return nil, 0, newGetRecordsDBError(err, "program costs")
	}
	views, err := db.programCostViews(programID, costs)
	if err != nil {
		return nil, 0, err
	}
	return views, total, nil
}

// FacilityOffersProgram reports whether facilityID offers programID now.
func (db *DB) FacilityOffersProgram(programID, facilityID uint) (bool, error) {
	var count int64
	if err := db.Table("facilities_programs").
		Where("program_id = ? AND facility_id = ? AND deleted_at IS NULL", programID, facilityID).
		Count(&count).Error; err != nil {
		return false, newGetRecordsDBError(err, "facilities_programs")
	}
	return count > 0, nil
}

// CreateProgramCost saves the new record cost, unless its dates overlap
// another live record of the program in the same scope. Then it saves nothing
// and returns the records in the way. Two records are in the same scope when
// they are for the same facility, or when either is statewide, so a facility's
// cost is never counted twice.
func (db *DB) CreateProgramCost(cost *models.ProgramCost) ([]models.CostConflict, error) {
	var conflicts []models.CostConflict
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockProgram(tx, cost.ProgramID); err != nil {
			return err
		}
		var err error
		if conflicts, err = findCostConflicts(tx, cost); err != nil || len(conflicts) > 0 {
			return err
		}
		if err := tx.Create(cost).Error; err != nil {
			return newCreateDBError(err, "program costs")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return conflicts, nil
}

// UpdateProgramCost changes cost record costID of program programID: it reads
// the record, lets edit change it (an error from edit is returned as it is and
// nothing is saved), and saves it, unless its dates then overlap another record
// in its scope (see CreateProgramCost). The read happens after the program's
// row is locked, so two edits of one record can't both start from the same
// copy and drop each other's changes.
func (db *DB) UpdateProgramCost(programID, costID uint, edit func(*models.ProgramCost) error) (*models.ProgramCost, []models.CostConflict, error) {
	var cost models.ProgramCost
	var conflicts []models.CostConflict
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockProgram(tx, programID); err != nil {
			return err
		}
		if err := tx.Where("program_id = ?", programID).First(&cost, costID).Error; err != nil {
			return newCostNotFoundDBError(err, "program cost")
		}
		if err := edit(&cost); err != nil {
			return err
		}
		var err error
		if conflicts, err = findCostConflicts(tx, &cost); err != nil || len(conflicts) > 0 {
			return err
		}
		// Save writes every column, so the other pricing method's columns
		// are cleared when the method changes.
		if err := tx.Save(&cost).Error; err != nil {
			return newUpdateDBError(err, "program costs")
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return &cost, conflicts, nil
}

// GetProgramCostUsage is what cost's metrics are measured from: the classes it
// pays for, which are its program's classes at its facility (at every
// facility for a statewide record) other than cancelled ones, and their
// enrollments. Completing a class leaves its end date as scheduled, so a
// Completed class's completion time comes from its history.
func (db *DB) GetProgramCostUsage(cost *models.ProgramCost) ([]models.CostClass, []models.CostEnrollment, error) {
	q := db.Table("program_class_cohorts AS c").
		Select("c.id, c.facility_id, f.name AS facility_name, f.timezone, c.capacity, c.start_dt AS start_date, c.end_dt AS end_date").
		Joins("JOIN facilities AS f ON f.id = c.facility_id").
		Where("c.program_id = ? AND c.deleted_at IS NULL AND c.status <> ?", cost.ProgramID, models.Cancelled)
	if cost.FacilityID != nil {
		q = q.Where("c.facility_id = ?", *cost.FacilityID)
	}
	var classes []models.CostClass
	if err := q.Order("c.id").Scan(&classes).Error; err != nil {
		return nil, nil, newGetRecordsDBError(err, "program classes")
	}
	if len(classes) == 0 {
		return classes, nil, nil
	}
	ids := make([]uint, 0, len(classes))
	for _, c := range classes {
		ids = append(ids, c.ID)
	}

	// Each change of a Completed class to Completed, oldest first, so the last
	// one is when it was completed.
	var completions []struct {
		ParentRefID uint
		CreatedAt   time.Time
	}
	if err := db.Table("program_classes_history AS h").
		Select("h.parent_ref_id, h.created_at").
		Joins("JOIN program_class_cohorts AS c ON c.id = h.parent_ref_id").
		Where("h.table_name = ? AND h.parent_ref_id IN ? AND c.status = ?", models.TableNameCohort, ids, models.Completed).
		Where("h.after_update->>'status' = ? AND h.before_update->>'status' IS DISTINCT FROM ?", models.Completed, models.Completed).
		Order("h.created_at, h.id").Scan(&completions).Error; err != nil {
		return nil, nil, newGetRecordsDBError(err, "program class history")
	}
	completedAt := make(map[uint]time.Time, len(completions))
	for _, c := range completions {
		completedAt[c.ParentRefID] = c.CreatedAt
	}
	for i := range classes {
		if t, ok := completedAt[classes[i].ID]; ok {
			classes[i].CompletedAt = &t
		}
	}

	var enrollments []models.CostEnrollment
	if err := db.Table("program_class_enrollments").
		Select("user_id, cohort_id, enrollment_status AS status, enrolled_at, enrollment_ended_at AS ended_at").
		Where("cohort_id IN ? AND deleted_at IS NULL", ids).
		Order("id").Scan(&enrollments).Error; err != nil {
		return nil, nil, newGetRecordsDBError(err, "program class enrollments")
	}
	return classes, enrollments, nil
}

// lockProgram locks program programID's row until tx ends. Every cost save
// takes it first, so the saves of one program's records run one at a time and
// two of them can't both pass the overlap check.
func lockProgram(tx *gorm.DB, programID uint) error {
	var program models.Program
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&program, programID).Error; err != nil {
		return newCostNotFoundDBError(err, "program")
	}
	return nil
}

// findCostConflicts is the live records of cost's program, other than cost,
// whose dates overlap cost's and whose scope is cost's (see CreateProgramCost),
// earliest first.
func findCostConflicts(tx *gorm.DB, cost *models.ProgramCost) ([]models.CostConflict, error) {
	q := tx.Table("program_costs AS pc").
		Select("pc.id, pc.facility_id, f.name AS facility_name, pc.start_date, pc.end_date").
		Joins("LEFT JOIN facilities AS f ON f.id = pc.facility_id").
		Where("pc.program_id = ? AND pc.deleted_at IS NULL AND pc.id <> ?", cost.ProgramID, cost.ID).
		Where("pc.start_date <= ? AND pc.end_date >= ?", cost.EndDate, cost.StartDate)
	if cost.FacilityID != nil {
		q = q.Where("(pc.facility_id IS NULL OR pc.facility_id = ?)", *cost.FacilityID)
	}
	var rows []struct {
		ID           uint
		FacilityID   *uint
		FacilityName *string
		StartDate    time.Time
		EndDate      time.Time
	}
	if err := q.Order("pc.start_date, pc.id").Scan(&rows).Error; err != nil {
		return nil, newGetRecordsDBError(err, "program costs")
	}
	conflicts := make([]models.CostConflict, 0, len(rows))
	for _, row := range rows {
		name := models.StatewideCostName
		if row.FacilityID != nil && row.FacilityName != nil {
			name = *row.FacilityName
		}
		conflicts = append(conflicts, models.CostConflict{
			ID: row.ID, FacilityID: row.FacilityID, FacilityName: name,
			StartDate: row.StartDate.UTC(), EndDate: row.EndDate.UTC(),
		})
	}
	return conflicts, nil
}

// programFundingType is program programID's funding type, or a not-found error
// when there is no such program.
func (db *DB) programFundingType(programID uint) (models.FundingType, error) {
	var program models.Program
	if err := db.Select("id", "funding_type").First(&program, programID).Error; err != nil {
		return "", newCostNotFoundDBError(err, "program")
	}
	return program.FundingType, nil
}

// programCostViews adds each record's facility name, its program's funding
// type and its total.
func (db *DB) programCostViews(programID uint, costs []models.ProgramCost) ([]models.ProgramCostView, error) {
	fundingType, err := db.programFundingType(programID)
	if err != nil {
		return nil, err
	}
	var facilityIDs []uint
	for _, c := range costs {
		if c.FacilityID != nil {
			facilityIDs = append(facilityIDs, *c.FacilityID)
		}
	}
	names := map[uint]string{}
	if len(facilityIDs) > 0 {
		var facilities []models.Facility
		if err := db.Unscoped().Select("id", "name").Where("id IN ?", facilityIDs).Find(&facilities).Error; err != nil {
			return nil, newGetRecordsDBError(err, "facilities")
		}
		for _, f := range facilities {
			names[f.ID] = f.Name
		}
	}
	views := make([]models.ProgramCostView, 0, len(costs))
	for _, c := range costs {
		c.StartDate, c.EndDate = c.StartDate.UTC(), c.EndDate.UTC()
		view := models.ProgramCostView{ProgramCost: c, FundingType: fundingType, TotalCents: c.TotalCents()}
		if c.FacilityID != nil {
			if name, ok := names[*c.FacilityID]; ok {
				view.FacilityName = &name
			}
		}
		views = append(views, view)
	}
	return views, nil
}
