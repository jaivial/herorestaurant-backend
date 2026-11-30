package api

import (
	"strings"

	"preactvillacarmen/internal/giftcards"
)

// botGiftCardsHolidaySummary states the EFFECTIVE holiday rule after a save so
// the model reports it right (QA prod 2026-12-01: it read holidayExceptions as
// "excluded dates" and announced the opposite of what was saved).
func botGiftCardsHolidaySummary(p *giftcards.Product) string {
	if p == nil {
		return ""
	}
	if p.AllowHolidays {
		return "Festivos: vale en TODOS los festivos."
	}
	if len(p.HolidayExceptions) == 0 {
		return "Festivos: no vale en ningún festivo."
	}
	return "Festivos: no vale en festivos salvo " + strings.Join(p.HolidayExceptions, ", ") + "."
}
