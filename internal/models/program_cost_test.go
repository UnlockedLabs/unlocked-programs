package models

import (
	"testing"
	"time"
)

func TestDefaultCostEndDate(t *testing.T) {
	for start, want := range map[string]string{
		"2026-01-01": "2026-12-31",
		"2026-03-31": "2027-03-30",
		"2026-03-01": "2027-02-28",
		"2028-02-29": "2029-02-28", // a leap day
		"2027-03-01": "2028-02-29", // into a leap year
	} {
		s, err := time.Parse(CostDateFormat, start)
		if err != nil {
			t.Fatal(err)
		}
		if got := DefaultCostEndDate(s).Format(CostDateFormat); got != want {
			t.Errorf("DefaultCostEndDate(%s) = %s, want %s", start, got, want)
		}
	}
}

func TestProgramCostTotalCents(t *testing.T) {
	seats, price, total := int64(20), int64(15000), int64(500000)
	if got := (ProgramCost{PricingMethod: PricingPerSeat, SeatsPurchased: &seats, PricePerSeatCents: &price}).TotalCents(); got != 300000 {
		t.Errorf("per seat total = %d, want 300000", got)
	}
	if got := (ProgramCost{PricingMethod: PricingBulk, TotalAmountCents: &total}).TotalCents(); got != total {
		t.Errorf("bulk total = %d, want %d", got, total)
	}
}
