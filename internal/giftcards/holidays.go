package giftcards

import (
	"context"
	"database/sql"
	"strings"
)

type Holiday struct {
	ID           int64  `json:"id"`
	Scope        string `json:"scope"`
	Date         string `json:"date"`
	Name         string `json:"name"`
	Global       bool   `json:"global"`
	RestaurantID *int   `json:"restaurantId"`
}

var holidayScopes = map[string]bool{"ES": true, "CV": true, "LOCAL": true, "IMPORTANT": true}

// ListHolidays returns global + tenant rows between from and to (inclusive).
func (s *Service) ListHolidays(ctx context.Context, rid int, from, to string) ([]Holiday, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	q := `SELECT id, scope, DATE_FORMAT(date,'%Y-%m-%d'), name, restaurant_id IS NULL, restaurant_id FROM holiday_calendar
		WHERE (restaurant_id IS NULL OR restaurant_id = ?)`
	args := []any{rid}
	if from != "" && to != "" {
		q += " AND date BETWEEN ? AND ?"
		args = append(args, from, to)
	}
	rows, err := s.DB.QueryContext(ctx, q+" ORDER BY date, scope", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Holiday{}
	for rows.Next() {
		var h Holiday
		var rest sql.NullInt64
		if err := rows.Scan(&h.ID, &h.Scope, &h.Date, &h.Name, &h.Global, &rest); err != nil {
			return nil, err
		}
		if rest.Valid {
			v := int(rest.Int64)
			h.RestaurantID = &v
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Service) AddHoliday(ctx context.Context, rid int, h Holiday) (int64, error) {
	h.Scope = strings.ToUpper(strings.TrimSpace(h.Scope))
	if h.Scope == "" {
		h.Scope = "LOCAL"
	}
	if !holidayScopes[h.Scope] || !isISODate(h.Date) || strings.TrimSpace(h.Name) == "" {
		return 0, ErrInvalid
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, "INSERT INTO holiday_calendar (restaurant_id, scope, date, name) VALUES (?, ?, ?, ?)", rid, h.Scope, h.Date, strings.TrimSpace(h.Name))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// DeleteHoliday only removes tenant-owned rows (global seed is read-only).
func (s *Service) DeleteHoliday(ctx context.Context, rid int, id int64) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, "DELETE FROM holiday_calendar WHERE id = ? AND restaurant_id = ?", id, rid)
	return affected(res, err)
}

// blockingHolidays maps date -> name for days that count as festivos
// (IMPORTANT dates are informative and never block).
func (s *Service) blockingHolidays(ctx context.Context, rid int, from, to string) (map[string]string, error) {
	list, err := s.ListHolidays(ctx, rid, from, to)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, h := range list {
		if h.Scope != "IMPORTANT" {
			out[h.Date] = h.Name
		}
	}
	return out, nil
}
