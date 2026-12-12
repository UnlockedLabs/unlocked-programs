package models

import "time"

// PricingMethod is how a cost record prices a program.
type PricingMethod string

const (
	// PricingPerSeat is a price per seat times the seats purchased.
	PricingPerSeat PricingMethod = "per_seat"
	// PricingBulk is one amount for the whole program.
	PricingBulk PricingMethod = "bulk"
)

// CostDateFormat is how a cost record's dates are written in requests and
// error messages.
const CostDateFormat = "2006-01-02"

// ProgramCost is what a facility, or the whole state when FacilityID is nil,
// pays for a program from StartDate to EndDate, both days included. Money is in
// cents. The funding type isn't stored here: it is the program's.
type ProgramCost struct {
	DatabaseFields
	ProgramID         uint          `json:"program_id" gorm:"not null"`
	FacilityID        *uint         `json:"facility_id"`
	PricingMethod     PricingMethod `json:"pricing_method" gorm:"size:16;not null"`
	StartDate         time.Time     `json:"start_date" gorm:"type:date;not null"`
	EndDate           time.Time     `json:"end_date" gorm:"type:date;not null"`
	SeatsPurchased    *int64        `json:"seats_purchased"`
	PricePerSeatCents *int64        `json:"price_per_seat_cents"`
	TotalAmountCents  *int64        `json:"total_amount_cents"`
}

func (ProgramCost) TableName() string { return "program_costs" }

// TotalCents is what the record costs in all: seats times the price per seat,
// or the bulk amount.
func (c ProgramCost) TotalCents() int64 {
	if c.PricingMethod == PricingPerSeat && c.SeatsPurchased != nil && c.PricePerSeatCents != nil {
		return *c.SeatsPurchased * *c.PricePerSeatCents
	}
	if c.TotalAmountCents != nil {
		return *c.TotalAmountCents
	}
	return 0
}

// Covers reports whether day is a day of the record's period.
func (c ProgramCost) Covers(day time.Time) bool {
	day = DateOf(day)
	return !day.Before(DateOf(c.StartDate)) && !day.After(DateOf(c.EndDate))
}

// DefaultCostEndDate is the end of a cost record that names only its start:
// the day before the same date a year later, so the record covers 12 months.
// A record starting 2026-01-01 ends 2026-12-31, and one starting 2028-02-29
// ends 2029-02-28.
func DefaultCostEndDate(start time.Time) time.Time {
	return time.Date(start.Year()+1, start.Month(), start.Day()-1, 0, 0, 0, 0, time.UTC)
}

// ProgramCostView is a cost record as the routes answer with it, with the
// facility's name (nil for a statewide record), the program's funding type and
// the record's total.
type ProgramCostView struct {
	ProgramCost
	FacilityName *string     `json:"facility_name"`
	FundingType  FundingType `json:"funding_type"`
	TotalCents   int64       `json:"total_cents"`
}

// StatewideCostName is how a statewide record is named in a conflict.
const StatewideCostName = "Statewide"

// CostConflict is a live cost record whose dates overlap the record being
// saved.
type CostConflict struct {
	ID           uint      `json:"id"`
	FacilityID   *uint     `json:"facility_id"`
	FacilityName string    `json:"facility_name"`
	StartDate    time.Time `json:"start_date"`
	EndDate      time.Time `json:"end_date"`
}
