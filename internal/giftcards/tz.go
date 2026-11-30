package giftcards

import (
	"database/sql"
	"time"
	_ "time/tzdata" // Europe/Madrid available on minimal images
)

// Loc is the restaurant wall-clock zone. MySQL DATETIME columns hold Madrid
// wall time (NOW() in the server zone) while the driver decodes them as UTC,
// so every DB time goes through AsLocal before formatting or comparing.
// Coordination id: gift_cards_v1.tz
var Loc = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Madrid"); err == nil {
		return l
	}
	return time.Local
}()

// AsLocal re-reads a driver time's wall clock in Loc.
func AsLocal(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), Loc)
}

// FmtTime is the single RFC3339 serializer (offset +01:00/+02:00).
func FmtTime(t time.Time) string { return AsLocal(t).Format(time.RFC3339) }

func fmtTimePtr(nt sql.NullTime) *string {
	if !nt.Valid {
		return nil
	}
	v := FmtTime(nt.Time)
	return &v
}
