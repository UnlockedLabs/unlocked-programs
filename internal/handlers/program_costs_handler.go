package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-programs/internal/database"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
)

// The cost routes: what a facility, or the whole state, pays for a program.
// They check the Program Costs screen, and costAdmin limits them to Admin
// location and system admins.

// costAdmin passes Admin location and system admins.
func costAdmin(_ *http.Request, c *identity.Claims) bool {
	return c.CanSwitchFacility()
}

// programCostForm is a cost record as a request sends it. Dates are
// YYYY-MM-DD. A create may leave out end_date for a record of 12 months. An
// edit sends only what changes, and can't change facility_id.
type programCostForm struct {
	FacilityID        *uint                 `json:"facility_id"`
	PricingMethod     *models.PricingMethod `json:"pricing_method"`
	StartDate         *string               `json:"start_date"`
	EndDate           *string               `json:"end_date"`
	SeatsPurchased    *int64                `json:"seats_purchased"`
	PricePerSeatCents *int64                `json:"price_per_seat_cents"`
	TotalAmountCents  *int64                `json:"total_amount_cents"`
}

func (srv *server) handleIndexProgramCosts(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	facilityID, err := facilityIDParam(r)
	if err != nil {
		return err
	}
	page, perPage := getPaginationInfo(r)
	costs, total, err := srv.store.ListProgramCosts(programID, facilityID, page, perPage)
	if err != nil {
		log.add("program_id", programID)
		return newDatabaseServiceError(err)
	}
	return writePaginatedResponse(w, http.StatusOK, costs, models.NewPaginationInfo(page, perPage, total))
}

func (srv *server) handleShowProgramCost(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	costID, err := uintPathValue(r, "cost_id", "cost ID")
	if err != nil {
		return err
	}
	cost, err := srv.store.GetProgramCost(programID, costID)
	if err != nil {
		log.add("program_id", programID)
		log.add("cost_id", costID)
		return newDatabaseServiceError(err)
	}
	return writeJsonResponse(w, http.StatusOK, cost)
}

// handleShowProgramCostMetrics answers with what a cost record's money bought:
// utilization, unused spend and cost per outcome. Today is the caller's.
func (srv *server) handleShowProgramCostMetrics(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	costID, err := uintPathValue(r, "cost_id", "cost ID")
	if err != nil {
		return err
	}
	log.add("program_id", programID)
	log.add("cost_id", costID)
	cost, err := srv.store.GetProgramCost(programID, costID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	from, to := models.CostUsageWindow(cost.ProgramCost)
	classes, enrollments, err := srv.store.GetCostUsage([]uint{programID}, cost.FacilityID, from, to)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return writeJsonResponse(w, http.StatusOK, models.CalculateCostMetrics(cost.ProgramCost, costToday(r), classes, enrollments))
}

// handleShowProgramCostSummary answers with a program's cost as its Statewide
// Program View shows it, or with facility_id as its view at that facility
// does: the records of the current period (or the last one, or the next),
// their metrics and their figures added up.
func (srv *server) handleShowProgramCostSummary(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	facilityID, err := facilityIDParam(r)
	if err != nil {
		return err
	}
	log.add("program_id", programID)
	costs, err := srv.store.GetProgramCostRecords(programID, facilityID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	offered, err := srv.store.GetProgramCostFacilities(programID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	usage, err := costUsage(srv.store, costs)
	if err != nil {
		return err
	}
	return writeJsonResponse(w, http.StatusOK, models.SummarizeProgramCosts(costs, offered, facilityID, costToday(r), usage))
}

// handleIndexProgramCostComparison answers with every program's cost over its
// current period, for the Program Tracking Insights page: at one facility
// with facility_id, where a statewide record counts as that facility's share,
// or at all of them.
func (srv *server) handleIndexProgramCostComparison(w http.ResponseWriter, r *http.Request, log sLog) error {
	facilityID, err := facilityIDParam(r)
	if err != nil {
		return err
	}
	costs, err := srv.store.GetCostComparisonRecords(facilityID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	today := costToday(r)
	costs = slices.DeleteFunc(costs, func(c models.ProgramCostView) bool { return !c.Covers(today) })
	programs, err := srv.store.GetCostPrograms(facilityID, costProgramIDs(costs))
	if err != nil {
		return newDatabaseServiceError(err)
	}
	usage, err := costUsage(srv.store, costs)
	if err != nil {
		return err
	}
	return writeJsonResponse(w, http.StatusOK, models.CompareProgramCosts(programs, costs, facilityID, today, usage))
}

// costUsage is the classes and enrollments costs are measured from, at every
// facility, so a statewide record can be split between them.
func costUsage(store *database.DB, costs []models.ProgramCostView) (models.CostUsage, error) {
	records := make([]models.ProgramCost, 0, len(costs))
	for _, c := range costs {
		records = append(records, c.ProgramCost)
	}
	from, to := models.CostUsageWindow(records...)
	classes, enrollments, err := store.GetCostUsage(costProgramIDs(costs), nil, from, to)
	if err != nil {
		return models.CostUsage{}, newDatabaseServiceError(err)
	}
	return models.NewCostUsage(classes, enrollments), nil
}

// costProgramIDs is the programs of costs, each once.
func costProgramIDs(costs []models.ProgramCostView) []uint {
	var ids []uint
	for _, c := range costs {
		if !slices.Contains(ids, c.ProgramID) {
			ids = append(ids, c.ProgramID)
		}
	}
	return ids
}

// costToday is today's date in the caller's time zone, which cost metrics are
// measured to.
func costToday(r *http.Request) time.Time {
	tz, err := time.LoadLocation(claimsFrom(r).TimeZone)
	if err != nil {
		tz = time.UTC
	}
	return models.DateIn(time.Now(), tz)
}

// facilityIDParam is the facility_id query parameter, nil when it's missing.
// The cost routes are for department and system admins, who may name any
// facility.
func facilityIDParam(r *http.Request) (*uint, error) {
	s := r.URL.Query().Get("facility_id")
	if s == "" {
		return nil, nil
	}
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil || id == 0 {
		if err == nil {
			err = errors.New("id is 0")
		}
		return nil, newInvalidQueryParamServiceError(err, "facility_id")
	}
	f := uint(id)
	return &f, nil
}

func (srv *server) handleCreateProgramCost(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	var form programCostForm
	if err := json.NewDecoder(r.Body).Decode(&form); err != nil {
		return newJSONReqBodyServiceError(err)
	}
	cost := models.ProgramCost{ProgramID: programID, FacilityID: form.FacilityID}
	if form.PricingMethod == nil {
		return newBadRequestServiceError(nil, "pricing_method is required")
	}
	if form.StartDate == nil {
		return newBadRequestServiceError(nil, "start_date is required")
	}
	if err := applyProgramCostForm(&cost, form); err != nil {
		return err
	}
	if form.EndDate == nil {
		cost.EndDate = models.DefaultCostEndDate(cost.StartDate)
	}
	if err := validateProgramCost(cost); err != nil {
		return err
	}
	if cost.FacilityID != nil {
		offered, err := srv.store.FacilityOffersProgram(programID, *cost.FacilityID)
		if err != nil {
			return newDatabaseServiceError(err)
		}
		if !offered {
			return newBadRequestServiceError(nil, "the facility doesn't offer this program")
		}
	}
	log.add("program_id", programID)
	conflicts, err := srv.WithUserContext(r).CreateProgramCost(&cost)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return srv.writeProgramCost(w, log, &cost, conflicts, http.StatusCreated)
}

func (srv *server) handleUpdateProgramCost(w http.ResponseWriter, r *http.Request, log sLog) error {
	programID, err := uintPathValue(r, "program_id", "program ID")
	if err != nil {
		return err
	}
	costID, err := uintPathValue(r, "cost_id", "cost ID")
	if err != nil {
		return err
	}
	var form programCostForm
	if err := json.NewDecoder(r.Body).Decode(&form); err != nil {
		return newJSONReqBodyServiceError(err)
	}
	if form.FacilityID != nil {
		return newBadRequestServiceError(nil, "facility_id can't be changed; add a new record instead")
	}
	log.add("program_id", programID)
	// The form is applied to the record as the store reads it under the
	// program's lock, so a concurrent edit's changes are never written back.
	cost, conflicts, err := srv.WithUserContext(r).UpdateProgramCost(programID, costID, func(cost *models.ProgramCost) error {
		if err := applyProgramCostForm(cost, form); err != nil {
			return err
		}
		return validateProgramCost(*cost)
	})
	var svcErr serviceError
	if errors.As(err, &svcErr) {
		return svcErr
	}
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return srv.writeProgramCost(w, log, cost, conflicts, http.StatusOK)
}

// writeProgramCost answers with the saved cost, or with 409 and the records
// whose dates it overlaps when nothing was saved.
func (srv *server) writeProgramCost(w http.ResponseWriter, log sLog, cost *models.ProgramCost, conflicts []models.CostConflict, status int) error {
	if len(conflicts) > 0 {
		return writeProgramCostConflictResponse(w, conflicts)
	}
	log.add("cost_id", cost.ID)
	view, err := srv.store.GetProgramCost(cost.ProgramID, cost.ID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return writeJsonResponse(w, status, view)
}

// applyProgramCostForm copies the fields form sends onto cost. A change of
// pricing method clears the other method's amounts.
func applyProgramCostForm(cost *models.ProgramCost, form programCostForm) error {
	if form.PricingMethod != nil && *form.PricingMethod != cost.PricingMethod {
		cost.PricingMethod = *form.PricingMethod
		cost.SeatsPurchased, cost.PricePerSeatCents, cost.TotalAmountCents = nil, nil, nil
	}
	if form.StartDate != nil {
		d, err := parseCostDate(*form.StartDate, "start_date")
		if err != nil {
			return err
		}
		cost.StartDate = d
	}
	if form.EndDate != nil {
		d, err := parseCostDate(*form.EndDate, "end_date")
		if err != nil {
			return err
		}
		cost.EndDate = d
	}
	if form.SeatsPurchased != nil {
		cost.SeatsPurchased = form.SeatsPurchased
	}
	if form.PricePerSeatCents != nil {
		cost.PricePerSeatCents = form.PricePerSeatCents
	}
	if form.TotalAmountCents != nil {
		cost.TotalAmountCents = form.TotalAmountCents
	}
	return nil
}

// validateProgramCost checks a record before it is saved: per-seat records
// have seats and a price per seat and no total, bulk records a total and
// neither of the others, and the record ends on or after its start.
func validateProgramCost(cost models.ProgramCost) error {
	switch cost.PricingMethod {
	case models.PricingPerSeat:
		if cost.SeatsPurchased == nil || cost.PricePerSeatCents == nil {
			return newBadRequestServiceError(nil, "a per_seat record needs seats_purchased and price_per_seat_cents")
		}
		if cost.TotalAmountCents != nil {
			return newBadRequestServiceError(nil, "a per_seat record can't have total_amount_cents")
		}
		if *cost.SeatsPurchased <= 0 {
			return newBadRequestServiceError(nil, "seats_purchased must be more than 0")
		}
		if *cost.PricePerSeatCents < 0 {
			return newBadRequestServiceError(nil, "price_per_seat_cents can't be negative")
		}
	case models.PricingBulk:
		if cost.TotalAmountCents == nil {
			return newBadRequestServiceError(nil, "a bulk record needs total_amount_cents")
		}
		if cost.SeatsPurchased != nil || cost.PricePerSeatCents != nil {
			return newBadRequestServiceError(nil, "a bulk record can't have seats_purchased or price_per_seat_cents")
		}
		if *cost.TotalAmountCents < 0 {
			return newBadRequestServiceError(nil, "total_amount_cents can't be negative")
		}
	default:
		return newBadRequestServiceError(nil, fmt.Sprintf("pricing_method must be %q or %q", models.PricingPerSeat, models.PricingBulk))
	}
	if cost.EndDate.Before(cost.StartDate) {
		return newBadRequestServiceError(nil, "end_date can't be before start_date")
	}
	return nil
}

// parseCostDate reads a YYYY-MM-DD date.
func parseCostDate(s, field string) (time.Time, error) {
	d, err := time.Parse(models.CostDateFormat, s)
	if err != nil {
		return time.Time{}, newBadRequestServiceError(err, field+" must be a date like 2026-01-31")
	}
	return d, nil
}

// uintPathValue is the path parameter param as an ID.
func uintPathValue(r *http.Request, param, name string) (uint, error) {
	id, err := strconv.ParseUint(r.PathValue(param), 10, 32)
	if err != nil || id == 0 {
		if err == nil {
			err = errors.New("id is 0")
		}
		return 0, newInvalidIdServiceError(err, name)
	}
	return uint(id), nil
}

// writeProgramCostConflictResponse answers 409 with the records in the way,
// naming each one's facility (or Statewide) and dates.
func writeProgramCostConflictResponse(w http.ResponseWriter, conflicts []models.CostConflict) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	resp := resource[[]models.CostConflict]{Message: programCostConflictMessage(conflicts), Data: conflicts}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		return newResponseServiceError(err)
	}
	return nil
}

func programCostConflictMessage(conflicts []models.CostConflict) string {
	parts := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		parts = append(parts, fmt.Sprintf("%s from %s to %s", c.FacilityName,
			c.StartDate.Format(models.CostDateFormat), c.EndDate.Format(models.CostDateFormat)))
	}
	return "These dates overlap an existing cost record: " + strings.Join(parts, "; ") + ". " + programCostOverlapReason
}

// programCostOverlapReason tells the user why an overlapping record is refused.
const programCostOverlapReason = "A program's cost is counted once per day: two records for the same facility " +
	"can't share a day, and a statewide record covers every facility, so it can't share a day with any other record."
