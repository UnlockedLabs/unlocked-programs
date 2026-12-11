package handlers

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/features"
	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
)

/*
* @Query Params:
* ?page=: page
* ?perPage=: perPage
* ?sort=: sort
* ?search=: search
* ?searchFields=: searchFields
 */
func (srv *server) handleIndexPrograms(w http.ResponseWriter, r *http.Request, log sLog) error {
	args := getQueryContext(r)
	programs, err := srv.store.GetPrograms(&args)
	if err != nil {
		log.add("search_query", args.Search)
		return newDatabaseServiceError(err)
	}
	return writePaginatedResponse(w, http.StatusOK, programs, args.IntoMeta())
}

func (srv *server) handleIndexProgramsFacilitiesStats(w http.ResponseWriter, r *http.Request, log sLog) error {
	args := getQueryContext(r)
	timeFilter, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil {
		timeFilter = -1
	}
	var programs models.ProgramsFacilitiesStats
	if !claimsFrom(r).CanSwitchFacility() {
		programs, err = srv.store.GetProgramsFacilityStats(&args, timeFilter)
	} else {
		programs, err = srv.store.GetProgramsFacilitiesStats(&args, timeFilter)
	}

	if err != nil {
		return newDatabaseServiceError(err)
	}

	return writeJsonResponse(w, http.StatusOK, programs)
}

func (srv *server) handleIndexProgramsOverviewTable(w http.ResponseWriter, r *http.Request, log sLog) error {
	args := getQueryContext(r)
	claims := claimsFrom(r)
	// An admin at an institution sees its programs; one who sees every
	// facility sees them all.
	ownFacility := !claims.CanSwitchFacility()
	timeFilter, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil {
		timeFilter = -1
	}
	includeArchived := r.URL.Query().Get("include_archived") == "true"
	filters := make(map[string]string, 11)
	for key, values := range r.URL.Query() {
		if strings.HasPrefix(key, "filter_") && len(values) > 0 {
			filters[strings.TrimPrefix(key, "filter_")] = values[0]
		}
	}
	programs, err := srv.store.GetProgramsOverviewTable(&args, timeFilter, includeArchived, ownFacility, filters)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	for i := range programs {
		programs[i].Source = "unlocked"
	}
	if !ownFacility {
		if err := srv.addFacilityNames(r.Context(), programs); err != nil {
			return newDatabaseServiceError(err)
		}
	}
	if claims.HasFeature(features.ProviderPlatforms) {
		if canvasPrograms, canvasErr := srv.getCanvasProviderPrograms(args.FacilityID, ownFacility); canvasErr != nil {
			log.errorf("failed to fetch canvas provider programs: %v", canvasErr)
		} else {
			canvasPrograms = filterCanvasPrograms(canvasPrograms, &args, filters)
			dbTotal := args.Total
			args.Total += int64(len(canvasPrograms))
			programs = append(programs, canvasPageSlice(canvasPrograms, dbTotal, &args)...)
		}
	}
	return writePaginatedResponse(w, http.StatusOK, programs, args.IntoMeta())
}

// addFacilityNames fills in the facilities each program's facility count
// counts, for the admins who see that count.
func (srv *server) addFacilityNames(ctx context.Context, programs []models.ProgramsOverviewTable) error {
	ids := make([]uint, len(programs))
	for i := range programs {
		ids[i] = programs[i].ProgramID
	}
	names, err := srv.store.GetActiveFacilityNames(ctx, ids)
	if err != nil {
		return err
	}
	for i := range programs {
		programs[i].FacilityNames = names[programs[i].ProgramID]
	}
	return nil
}

func (srv *server) handleShowProgram(w http.ResponseWriter, r *http.Request, log sLog) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	if uint(id) >= models.CanvasProgramIDOffset {
		return srv.handleShowCanvasProgram(w, r, log, uint(id))
	}

	claims := claimsFrom(r)
	facilityID := claims.FacilityID
	args := getQueryContext(r)
	if args.Params.Get("facility_id") != "" {
		facilityID = args.FacilityID
	} else if claims.CanSwitchFacility() {
		facilityID = 0
	}

	program, err := srv.store.GetProgramByID(id)
	if err != nil {
		log.add("program_id", id)
		return newDatabaseServiceError(err)
	}

	overview, err := srv.store.FetchEnrollmentMetrics(id, facilityID)
	if err != nil {
		log.add("program_id", id)
		return newDatabaseServiceError(err)
	}

	activeClassFacilityIDs, err := srv.store.GetActiveClassFacilityIDs(r.Context(), id)
	if err != nil {
		log.add("program_id", id)
		return newDatabaseServiceError(err)
	}
	overview.Program = *program
	overview.ActiveClassFacilityIDs = activeClassFacilityIDs
	return writeJsonResponse(w, http.StatusOK, overview)
}

type ProgramForm struct {
	Name                 string                     `json:"name"`
	Description          string                     `json:"description"`
	FundingType          models.FundingType         `json:"funding_type"`
	CreditTypes          []models.ProgramCreditType `json:"credit_types"`
	IsActive             bool                       `json:"is_active"`
	ProgramTypes         []models.ProgramType       `json:"program_types"`
	Facilities           []int                      `json:"facilities"`
	HasProgramCompletion *bool                      `json:"has_program_completion"`
}

func (srv *server) handleCreateProgram(w http.ResponseWriter, r *http.Request, log sLog) error {
	claims := claimsFrom(r)
	var program ProgramForm
	err := json.NewDecoder(r.Body).Decode(&program)
	if err != nil {
		return newJSONReqBodyServiceError(err)
	}
	program.Facilities, err = programFacilities(claims, program.Facilities)
	if err != nil {
		return err
	}
	if err := srv.requireInstitutions(models.IterMap(func(id int) uint { return uint(id) }, program.Facilities)...); err != nil {
		return err
	}

	newProg := models.Program{
		Name:                 program.Name,
		Description:          program.Description,
		FundingType:          program.FundingType,
		IsActive:             program.IsActive,
		ProgramTypes:         program.ProgramTypes,
		ProgramCreditTypes:   program.CreditTypes,
		HasProgramCompletion: program.HasProgramCompletion != nil && *program.HasProgramCompletion,
	}

	err = srv.WithUserContext(r).CreateProgram(&newProg)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	log.add("program_id", newProg.ID)
	facilityPrograms := models.IterMap(func(id int) models.FacilitiesPrograms {
		return models.FacilitiesPrograms{
			FacilityID: uint(id),
			ProgramID:  newProg.ID,
		}
	}, program.Facilities)
	if err := srv.WithUserContext(r).Model(&models.FacilitiesPrograms{}).Create(&facilityPrograms).Error; err != nil {
		log.info("Error creating facility program: " + err.Error())
	}
	return writeJsonResponse(w, http.StatusCreated, newProg)
}

// programFacilities is where a program an admin saves is offered. An admin at
// an institution offers programs only there, so their list may name no other
// facility and an empty one means theirs. An admin who sees every facility
// must choose at least one.
func programFacilities(claims *identity.Claims, ids []int) ([]int, error) {
	if claims.CanSwitchFacility() {
		if len(ids) == 0 {
			return nil, newBadRequestServiceError(errors.New("no facilities"), "Choose at least one facility")
		}
		return ids, nil
	}
	for _, id := range ids {
		if uint(id) != claims.FacilityID {
			return nil, newForbiddenServiceError(errors.New("facility outside the admin's own"),
				"You can only offer programs at your own facility")
		}
	}
	return []int{int(claims.FacilityID)}, nil
}

func (srv *server) handleUpdateProgram(w http.ResponseWriter, r *http.Request, log sLog) error {
	claims := claimsFrom(r)
	var programForm ProgramForm
	err := json.NewDecoder(r.Body).Decode(&programForm)
	if err != nil {
		return newJSONReqBodyServiceError(err)
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	programForm.Facilities, err = programFacilities(claims, programForm.Facilities)
	if err != nil {
		return err
	}
	if err := srv.requireInstitutions(models.IterMap(func(id int) uint { return uint(id) }, programForm.Facilities)...); err != nil {
		return err
	}
	programID := uint(id)
	theProg := models.Program{
		DatabaseFields: models.DatabaseFields{
			ID:           programID,
			UpdateUserID: models.UintPtr(claims.UserID),
		},
		Name:               programForm.Name,
		Description:        programForm.Description,
		FundingType:        programForm.FundingType,
		IsActive:           programForm.IsActive,
		ProgramTypes:       programForm.ProgramTypes,
		ProgramCreditTypes: programForm.CreditTypes,
	}

	// HasProgramCompletion is passed as the raw *bool rather than resolved here: the
	// column IS in UpdateProgram's Select list, so it is always written, and an omitted
	// field would otherwise decode to false and silently clear the flag. Resolving it
	// against a row this handler read separately would reintroduce a lost update, so
	// UpdateProgram resolves it against the row it has locked.
	updated, updateErr := srv.WithUserContext(r).UpdateProgram(&theProg, programForm.Facilities, programForm.HasProgramCompletion)
	if updateErr != nil {
		return newDatabaseServiceError(updateErr)
	}
	return writeJsonResponse(w, http.StatusOK, updated)
}

const programStatusBodyMessage = "body must set is_active (true or false) or archived_at (an RFC 3339 time)"

// archived_at is raw so a JSON null (clear the archive) stays distinct from a
// missing key (leave it alone).
type programStatusRequest struct {
	IsActive   *bool           `json:"is_active"`
	ArchivedAt json.RawMessage `json:"archived_at"`
}

func (b programStatusRequest) validate() (models.ProgramStatusUpdate, error) {
	upd := models.ProgramStatusUpdate{IsActive: b.IsActive, ArchivedAtSet: len(b.ArchivedAt) > 0}
	if upd.ArchivedAtSet && string(b.ArchivedAt) != "null" {
		var at string
		if err := json.Unmarshal(b.ArchivedAt, &at); err != nil {
			return upd, err
		}
		if _, err := time.Parse(time.RFC3339, at); err != nil {
			return upd, err
		}
		upd.ArchivedAt = &at
	}
	if upd.IsActive == nil && upd.ArchivedAt == nil {
		return upd, errors.New("neither is_active nor archived_at is set")
	}
	return upd, nil
}

func (srv *server) handleUpdateProgramStatus(w http.ResponseWriter, r *http.Request, log sLog) error {
	var body programStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return newBadRequestServiceError(err, programStatusBodyMessage)
		}
		return newJSONReqBodyServiceError(err)
	}
	upd, err := body.validate()
	if err != nil {
		return newBadRequestServiceError(err, programStatusBodyMessage)
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	log.add("program_id", id)
	claims := claimsFrom(r)
	facilities, updated, err := srv.WithUserContext(r).UpdateProgramStatus(uint(id), claims.UserID, upd)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	payload := struct {
		Updated    bool     `json:"updated"`
		Facilities []string `json:"facilities"`
		Message    string   `json:"message"`
	}{
		Updated:    updated,
		Facilities: facilities,
	}

	if updated {
		payload.Message = "Program status updated successfully"
	} else {
		payload.Message = "Unable to archive program with active or scheduled classes"
	}

	return writeJsonResponse(w, http.StatusOK, payload)
}

func (srv *server) handleGetProgramArchiveCheck(w http.ResponseWriter, r *http.Request, log sLog) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	if uint(id) >= models.CanvasProgramIDOffset {
		return writeJsonResponse(w, http.StatusOK, struct {
			Facilities []string `json:"facilities"`
		}{Facilities: []string{}})
	}
	log.add("program_id", id)
	facilities, err := srv.store.GetProgramActiveClassFacilities(r.Context(), uint(id))
	if err != nil {
		return newDatabaseServiceError(err)
	}
	payload := struct {
		Facilities []string `json:"facilities"`
	}{
		Facilities: facilities,
	}
	return writeJsonResponse(w, http.StatusOK, payload)
}

func (srv *server) handleGetProgramDeleteCheck(w http.ResponseWriter, r *http.Request, log sLog) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	if uint(id) >= models.CanvasProgramIDOffset {
		return writeJsonResponse(w, http.StatusOK, struct {
			CanDelete bool                          `json:"can_delete"`
			Blockers  models.DeleteBlockingChildren `json:"blockers"`
		}{CanDelete: false, Blockers: models.DeleteBlockingChildren{}})
	}
	log.add("program_id", id)
	blockers, err := srv.store.ProgramBlockingChildren(id)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	payload := struct {
		CanDelete bool                          `json:"can_delete"`
		Blockers  models.DeleteBlockingChildren `json:"blockers"`
	}{
		CanDelete: !blockers.HasAny(),
		Blockers:  blockers,
	}
	return writeJsonResponse(w, http.StatusOK, payload)
}

func (srv *server) handleDeleteProgram(w http.ResponseWriter, r *http.Request, log sLog) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	log.add("program_id", id)

	blockers, err := srv.store.ProgramBlockingChildren(id)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	if blockers.HasAny() {
		log.info("program delete blocked by child records")
		return writeDeleteConflictResponse(w, "cannot delete: program has child records", blockers)
	}

	if err = srv.store.DeleteProgram(id); err != nil {
		return newDatabaseServiceError(err)
	}
	log.info("Program deleted")
	return writeJsonResponse(w, http.StatusNoContent, "Program deleted successfully")
}

func (srv *server) handleGetProgramHistory(w http.ResponseWriter, r *http.Request, log sLog) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return newInvalidIdServiceError(err, "program ID")
	}
	if uint(id) >= models.CanvasProgramIDOffset {
		args := getQueryContext(r)
		return writePaginatedResponse(w, http.StatusOK,
			[]models.ChangeLogEntry{},
			models.NewPaginationInfo(1, args.PerPage, 0))
	}
	args := getQueryContext(r)
	categories := r.URL.Query()["categories"]
	historyEvents, err := srv.store.GetChangeLogEntries(&args, "programs", id, categories)
	if err != nil {
		return err
	}
	pageMeta, createdByDetails, err := srv.getCreatedByForHistory(id, "programs", args.IntoMeta(), &args, len(historyEvents), categories)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	if createdByDetails.Action != "" {
		historyEvents = append(historyEvents, createdByDetails)
	}
	return writePaginatedResponse(w, http.StatusOK, historyEvents, pageMeta)
}

func (srv *server) getCreatedByForHistory(id int, tableName string, pageMeta models.PaginationMeta, args *models.QueryContext, numOfHistoryEvents int, categories []string) (models.PaginationMeta, models.ActivityHistoryResponse, error) {
	var (
		createdByDetails models.ActivityHistoryResponse
		err              error
	)
	if int(args.Total) == args.PerPage {
		pageMeta.LastPage++
		pageMeta.Total++
	}
	if (args.Total == 0 || (int64(args.Page) == int64(pageMeta.LastPage) && numOfHistoryEvents < args.PerPage)) && (len(categories) == 0 || slices.Contains(categories, "info")) { //add get class created by here
		switch tableName {
		case models.TableNamePrograms:
			createdByDetails, err = srv.store.GetProgramCreatedAtAndBy(id, args)
			if err != nil {
				return pageMeta, createdByDetails, newDatabaseServiceError(err)
			}
			prog := "program"
			createdByDetails.FieldName = &prog
		case models.TableNameCohort:
			createdByDetails, err = srv.store.GetClassCreatedAtAndBy(id, args)
			if err != nil {
				return pageMeta, createdByDetails, newDatabaseServiceError(err)
			}
			class := "class"
			createdByDetails.FieldName = &class
		default:
			return pageMeta, createdByDetails, newBadRequestServiceError(errors.New("table name not recognized"), fmt.Sprintf("table name %s not recognized", tableName))
		}
		createdByDetails.Action = models.ProgClassHistory
		//count this record only if there are history events
		if args.Total > 0 {
			pageMeta.Total++
		}
	}
	return pageMeta, createdByDetails, nil
}

func (srv *server) handleExportProgramCSV(w http.ResponseWriter, r *http.Request, log sLog) error {
	queryCtx := getQueryContext(r)
	csvData, err := srv.store.GetProgramsCSVData(&queryCtx)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	toCSV, err := models.ProgramDataToCSVFormat(csvData)
	if err != nil {
		return newInternalServerServiceError(err, "Failed to convert program data to CSV format")
	}
	date := time.Now().Format("2006-01-02")
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"Program-Data-%s.csv\"", date))
	w.WriteHeader(http.StatusOK)
	writer := csv.NewWriter(w)

	writeErr := writer.WriteAll(toCSV)
	if writeErr != nil {
		return newInternalServerServiceError(writeErr, "Failed to write CSV data")
	}
	return nil
}

func (srv *server) handleGetProgramFilters(w http.ResponseWriter, r *http.Request, log sLog) error {
	type EnumResponse struct {
		FundingTypes []models.FundingType `json:"funding_types"`
		ProgramTypes []models.ProgType    `json:"program_types"`
		CreditTypes  []models.CreditType  `json:"credit_types"`
	}
	resp := EnumResponse{
		FundingTypes: models.AllFundingTypes,
		ProgramTypes: models.AllProgTypes,
		CreditTypes:  models.AllCreditTypes,
	}
	return writeJsonResponse(w, http.StatusOK, resp)
}
