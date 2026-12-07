package handlers

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"github.com/UnlockedLabs/unlocked-programs/internal/models"
)

func (srv *server) handleGetRooms(w http.ResponseWriter, r *http.Request, log sLog) error {
	facilityID := facilityScopedQueryContext(r).FacilityID
	log.add("facility_id", facilityID)
	rooms, err := srv.store.GetRoomsForFacility(facilityID)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return writeJsonResponse(w, http.StatusOK, rooms)
}

// requireInstitutions refuses any facility that isn't an institution, or
// doesn't exist: programs, classes and rooms belong to institutions, and an A
// location, such as Central Office, holds only staff.
func (srv *server) requireInstitutions(ids ...uint) error {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	facilities, err := srv.store.GetFacilitiesByIDs(ids)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	refused := newBadRequestServiceError(nil, "Programs, classes and rooms can only be at an institution")
	if len(facilities) != len(ids) {
		return refused
	}
	for _, f := range facilities {
		if f.LocationType != users.Institution {
			return refused
		}
	}
	return nil
}

// requireInstitutionID is requireFacilityID for a facility that must be an
// institution.
func (srv *server) requireInstitutionID(r *http.Request) (uint, error) {
	facilityID, err := requireFacilityID(r)
	if err != nil {
		return 0, err
	}
	return facilityID, srv.requireInstitutions(facilityID)
}

func (srv *server) handleCreateRoom(w http.ResponseWriter, r *http.Request, log sLog) error {
	facilityID, err := srv.requireInstitutionID(r)
	if err != nil {
		return err
	}
	var room models.Room
	if err := json.NewDecoder(r.Body).Decode(&room); err != nil {
		return newJSONReqBodyServiceError(err)
	}
	room.FacilityID = facilityID
	log.add("facility_id", facilityID)
	log.add("room_name", room.Name)
	created, err := srv.store.CreateRoom(&room)
	if err != nil {
		return newDatabaseServiceError(err)
	}
	return writeJsonResponse(w, http.StatusCreated, created)
}

/**
* GET: /api/program-facilities/{facilityId}/instructors
 */
func (srv *server) handleGetFacilityInstructors(w http.ResponseWriter, r *http.Request, log sLog) error {
	facilityId, err := strconv.Atoi(r.PathValue("facilityId"))
	if err != nil {
		return newInvalidIdServiceError(err, "facility ID")
	}

	instructors, err := srv.store.GetFacilityInstructors(facilityId)
	if err != nil {
		return newDatabaseServiceError(err)
	}

	return writeJsonResponse(w, http.StatusOK, instructors)
}
