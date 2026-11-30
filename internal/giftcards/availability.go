package giftcards

import (
	"context"
	"fmt"
	"time"
)

// DayCapacity is what the restaurant calendar says about one day.
type DayCapacity struct {
	Closed bool
	Free   int // free seats; <0 means unknown (treated as available)
}

// CapacityProvider is implemented by the booking engine (api package).
type CapacityProvider interface {
	MonthCapacity(ctx context.Context, rid, year, month int) (map[string]DayCapacity, error)
}

type DayState struct {
	Date        string `json:"date"`
	State       string `json:"state"`
	HolidayName string `json:"holidayName,omitempty"`
}

// Bookable states a buyer may pick.
var bookableStates = map[string]bool{"available": true, "few": true, "holiday_allowed": true}

// EvaluateDay applies the contract rules in order: past, closed, capacity,
// validity, holiday. Pure so the same rules serve UI, checkout and scan.
func EvaluateDay(date, today time.Time, cap DayCapacity, people int, validUntil time.Time, holidayName string, holidayOK bool) DayState {
	st := DayState{Date: date.Format("2006-01-02"), HolidayName: holidayName}
	switch {
	case date.Before(today):
		st.State = "past"
	case cap.Closed:
		st.State = "closed"
	case cap.Free >= 0 && cap.Free <= 0:
		st.State = "full"
	case cap.Free >= 0 && cap.Free < people:
		st.State = "insufficient"
	case date.After(validUntil):
		st.State = "out_of_validity"
	case holidayName != "" && !holidayOK:
		st.State = "holiday_blocked"
	case holidayName != "":
		st.State = "holiday_allowed"
	case cap.Free >= 0 && cap.Free < people+10:
		st.State = "few"
	default:
		st.State = "available"
	}
	return st
}

// holidayAllowedFor: every product must allow the holiday (or except it).
func holidayAllowedFor(products []*Product, date string) bool {
	for _, p := range products {
		if p.AllowHolidays {
			continue
		}
		ok := false
		for _, d := range p.HolidayExceptions {
			if d == date {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func minValidity(products []*Product, today time.Time) time.Time {
	m := 0
	for _, p := range products {
		if m == 0 || p.ValidityMonths < m {
			m = p.ValidityMonths
		}
	}
	if m == 0 {
		m = 12
	}
	return today.AddDate(0, m, 0)
}

// MonthAvailability returns one state per day of month (YYYY-MM).
func (s *Service) MonthAvailability(ctx context.Context, rid int, cp CapacityProvider, month string, people int, products []*Product) ([]DayState, error) {
	first, err := time.ParseInLocation("2006-01", month, time.Local)
	if err != nil {
		return nil, fmt.Errorf("%w: month", ErrInvalid)
	}
	if people <= 0 {
		people = 1
	}
	last := first.AddDate(0, 1, -1)
	caps := map[string]DayCapacity{}
	if cp != nil {
		if caps, err = cp.MonthCapacity(ctx, rid, first.Year(), int(first.Month())); err != nil {
			return nil, err
		}
	}
	hol, err := s.blockingHolidays(ctx, rid, first.Format("2006-01-02"), last.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	validUntil := minValidity(products, today)
	out := make([]DayState, 0, 31)
	for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
		key := d.Format("2006-01-02")
		c, ok := caps[key]
		if !ok {
			c = DayCapacity{Free: -1}
		}
		out = append(out, EvaluateDay(d, today, c, people, validUntil, hol[key], holidayAllowedFor(products, key)))
	}
	return out, nil
}

// CheckBookingDate validates a chosen date with the same rules.
func (s *Service) CheckBookingDate(ctx context.Context, rid int, cp CapacityProvider, date string, people int, products []*Product) error {
	if !isISODate(date) {
		return fmt.Errorf("%w: fecha", ErrInvalid)
	}
	days, err := s.MonthAvailability(ctx, rid, cp, date[:7], people, products)
	if err != nil {
		return err
	}
	for _, d := range days {
		if d.Date == date {
			if !bookableStates[d.State] {
				return fmt.Errorf("%w: la fecha no está disponible (%s)", ErrInvalid, d.State)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: fecha", ErrInvalid)
}
