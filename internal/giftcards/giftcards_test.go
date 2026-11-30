package giftcards

import (
	"regexp"
	"testing"
	"time"
)

func TestEvaluateDayRulesOrder(t *testing.T) {
	today := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	valid := today.AddDate(0, 12, 0)
	day := func(d int) time.Time { return today.AddDate(0, 0, d) }
	cases := []struct {
		name   string
		date   time.Time
		cap    DayCapacity
		people int
		hol    string
		holOK  bool
		want   string
	}{
		{"past", day(-1), DayCapacity{Free: 50}, 2, "", true, "past"},
		{"closed wins over holiday", day(1), DayCapacity{Closed: true, Free: 50}, 2, "Navidad", false, "closed"},
		{"full", day(1), DayCapacity{Free: 0}, 2, "", true, "full"},
		{"insufficient", day(1), DayCapacity{Free: 3}, 4, "", true, "insufficient"},
		{"out of validity", day(400), DayCapacity{Free: 50}, 2, "", true, "out_of_validity"},
		{"holiday blocked", day(1), DayCapacity{Free: 50}, 2, "Navidad", false, "holiday_blocked"},
		{"holiday allowed", day(1), DayCapacity{Free: 50}, 2, "Navidad", true, "holiday_allowed"},
		{"few", day(1), DayCapacity{Free: 8}, 2, "", true, "few"},
		{"unknown capacity is available", day(1), DayCapacity{Free: -1}, 2, "", true, "available"},
	}
	for _, c := range cases {
		if got := EvaluateDay(c.date, today, c.cap, c.people, valid, c.hol, c.holOK).State; got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestHolidayExceptionAllowsDate(t *testing.T) {
	p := &Product{AllowHolidays: false, HolidayExceptions: []string{"2026-12-25"}}
	if !holidayAllowedFor([]*Product{p}, "2026-12-25") || holidayAllowedFor([]*Product{p}, "2027-01-01") {
		t.Fatal("exception handling wrong")
	}
}

func TestNewCodeFormat(t *testing.T) {
	re := regexp.MustCompile(`^VC-[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`)
	for i := 0; i < 200; i++ {
		if c := NewCode(); !re.MatchString(c) {
			t.Fatalf("bad code %s", c)
		}
	}
}

func TestCardStatus(t *testing.T) {
	now := time.Now()
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	cases := map[string]*Card{
		"pending_payment": {orderStatus: "pending", expires: future},
		"voided":          {orderStatus: "paid", voided: true, expires: future},
		"used":            {orderStatus: "paid", redeemed: true, expires: future},
		"expired":         {orderStatus: "paid", expires: past},
		"available":       {orderStatus: "paid", expires: future},
	}
	for want, c := range cases {
		if got := cardStatus(c, now); got != want {
			t.Errorf("got %s want %s", got, want)
		}
	}
}
