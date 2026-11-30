package giftcards

import (
	"context"
	"database/sql"
	"errors"
	"preactvillacarmen/internal/sqldb"
	"regexp"
	"strings"
)

const productCols = `p.id, p.restaurant_id, p.slug, p.name, COALESCE(p.description,''), p.price_cents, p.currency, p.people_per_card,
	p.validity_months, p.max_per_order, p.stock, p.allow_date_selection, p.require_date_selection, p.allow_holidays,
	COALESCE(p.conditions_md,''), p.image_url, p.seo_title, p.seo_description, p.seo_h1, p.canonical_url, p.og_image_url,
	p.noindex, p.jsonld_enabled, p.is_active, p.archived_at IS NOT NULL, p.sort_order,
	(SELECT COALESCE(SUM(i.quantity),0) FROM gift_card_order_items i JOIN gift_card_orders o ON o.id = i.order_id
	  WHERE i.product_id = p.id AND o.status IN ('pending','paid'))`

type scanner interface{ Scan(dest ...any) error }

func scanProduct(sc scanner) (*Product, error) {
	var p Product
	var stock sql.NullInt64
	var sold int
	if err := sc.Scan(&p.ID, &p.RestaurantID, &p.Slug, &p.Name, &p.Description, &p.PriceCents, &p.Currency, &p.PeoplePerCard,
		&p.ValidityMonths, &p.MaxPerOrder, &stock, &p.AllowDateSelection, &p.RequireDateSelection, &p.AllowHolidays,
		&p.ConditionsMD, &p.ImageURL, &p.SEO.Title, &p.SEO.Description, &p.SEO.H1, &p.SEO.CanonicalURL, &p.SEO.OGImageURL,
		&p.SEO.Noindex, &p.SEO.JSONLDEnabled, &p.IsActive, &p.Archived, &p.SortOrder, &sold); err != nil {
		return nil, err
	}
	if stock.Valid {
		v := int(stock.Int64)
		p.Stock = &v
		p.SoldOut = sold >= v
	}
	p.HolidayExceptions, p.Menus = []string{}, []MenuRef{}
	return &p, nil
}

// ProductFilter selects products. Public lists only active, non-archived.
type ProductFilter struct {
	OnlyActive bool
	ID         int64
	Slug       string
}

func (s *Service) ListProducts(ctx context.Context, rid int, f ProductFilter) ([]*Product, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	q := "SELECT " + productCols + " FROM gift_card_products p WHERE p.restaurant_id = ?"
	args := []any{rid}
	if f.OnlyActive {
		q += " AND p.is_active = 1 AND p.archived_at IS NULL"
	} else {
		q += " AND p.archived_at IS NULL"
	}
	if f.ID > 0 {
		q += " AND p.id = ?"
		args = append(args, f.ID)
	}
	if f.Slug != "" {
		q += " AND p.slug = ?"
		args = append(args, f.Slug)
	}
	q += " ORDER BY p.sort_order, p.id"
	rows, err := s.DB.QueryContext(ctx, s.q(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Product{}
	byID := map[int64]*Product{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
		byID[p.ID] = p
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	return out, s.attachProductRelations(ctx, rid, byID)
}

func (s *Service) attachProductRelations(ctx context.Context, rid int, byID map[int64]*Product) error {
	rows, err := s.DB.QueryContext(ctx, s.q(`SELECT pm.product_id, m.id, COALESCE(m.menu_title,'') FROM gift_card_product_menus pm
		JOIN gift_card_products p ON p.id = pm.product_id JOIN menus m ON m.id = pm.menu_id WHERE p.restaurant_id = ?`), rid)
	if err != nil {
		return err
	}
	for rows.Next() {
		var pid int64
		var m MenuRef
		if rows.Scan(&pid, &m.ID, &m.Name) == nil && byID[pid] != nil {
			byID[pid].Menus = append(byID[pid].Menus, m)
		}
	}
	rows.Close()
	rows, err = s.DB.QueryContext(ctx, s.q(`SELECT e.product_id, `+s.ymd("e.date")+` FROM gift_card_holiday_exceptions e
		JOIN gift_card_products p ON p.id = e.product_id WHERE p.restaurant_id = ?`), rid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var d string
		if rows.Scan(&pid, &d) == nil && byID[pid] != nil {
			byID[pid].HolidayExceptions = append(byID[pid].HolidayExceptions, d)
		}
	}
	return rows.Err()
}

func (s *Service) GetProduct(ctx context.Context, rid int, f ProductFilter) (*Product, error) {
	list, err := s.ListProducts(ctx, rid, f)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return list[0], nil
}

// ProductInput is the admin write shape (same JSON keys as Product).
type ProductInput struct {
	Product
	MenuIDs []int `json:"menuIds"`
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func Slugify(s string) string {
	r := strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n", "ç", "c", "à", "a", "è", "e", "ò", "o")
	return strings.Trim(slugRe.ReplaceAllString(r.Replace(strings.ToLower(strings.TrimSpace(s))), "-"), "-")
}

func (in *ProductInput) normalize() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || in.PriceCents < 0 {
		return ErrInvalid
	}
	if in.Slug = Slugify(in.Slug); in.Slug == "" {
		in.Slug = Slugify(in.Name)
	}
	if in.Currency == "" {
		in.Currency = "EUR"
	}
	in.Currency = strings.ToUpper(in.Currency)
	if in.PeoplePerCard <= 0 {
		in.PeoplePerCard = 1
	}
	if in.ValidityMonths <= 0 {
		in.ValidityMonths = 12
	}
	if in.MaxPerOrder <= 0 {
		in.MaxPerOrder = 10
	}
	if !in.AllowDateSelection {
		in.RequireDateSelection = false
	}
	if len(in.MenuIDs) == 0 {
		for _, m := range in.Menus {
			in.MenuIDs = append(in.MenuIDs, m.ID)
		}
	}
	return nil
}

// SaveProduct creates (id=0) or updates a product with its menus/exceptions.
func (s *Service) SaveProduct(ctx context.Context, rid int, id int64, in ProductInput, actor string) (*Product, error) {
	// An edit without slug keeps the published URL (QA prod 2026-11-30: a bot
	// edit of the conditions re-slugged menu-grupo-level-1-persona from the name
	// and broke the public landing).
	if id > 0 && strings.TrimSpace(in.Slug) == "" {
		if cur, err := s.GetProduct(ctx, rid, ProductFilter{ID: id}); err == nil && cur != nil {
			in.Slug = cur.Slug
		}
	}
	if err := in.normalize(); err != nil {
		return nil, err
	}
	ctx2, cancel := withTimeout(ctx)
	defer cancel()
	tx, err := s.DB.BeginTx(ctx2, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	args := []any{in.Name, in.Slug, in.Description, in.PriceCents, in.Currency, in.PeoplePerCard, in.ValidityMonths, in.MaxPerOrder, in.Stock,
		b2i(in.AllowDateSelection), b2i(in.RequireDateSelection), b2i(in.AllowHolidays), in.ConditionsMD, in.ImageURL,
		in.SEO.Title, in.SEO.Description, in.SEO.H1, in.SEO.CanonicalURL, in.SEO.OGImageURL, b2i(in.SEO.Noindex), b2i(in.SEO.JSONLDEnabled),
		b2i(in.IsActive), in.SortOrder}
	if id == 0 {
		newID, err := sqldb.InsertID(ctx2, s.Dialect, tx, s.q(`INSERT INTO gift_card_products (name, slug, description, price_cents, currency, people_per_card,
			validity_months, max_per_order, stock, allow_date_selection, require_date_selection, allow_holidays, conditions_md, image_url,
			seo_title, seo_description, seo_h1, canonical_url, og_image_url, noindex, jsonld_enabled, is_active, sort_order, restaurant_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`), "id", append(args, rid)...)
		if err != nil {
			return nil, err
		}
		id = newID
	} else {
		res, err := tx.ExecContext(ctx2, s.q(`UPDATE gift_card_products SET name=?, slug=?, description=?, price_cents=?, currency=?, people_per_card=?,
			validity_months=?, max_per_order=?, stock=?, allow_date_selection=?, require_date_selection=?, allow_holidays=?, conditions_md=?, image_url=?,
			seo_title=?, seo_description=?, seo_h1=?, canonical_url=?, og_image_url=?, noindex=?, jsonld_enabled=?, is_active=?, sort_order=?
			WHERE restaurant_id = ? AND id = ? AND archived_at IS NULL`), append(args, rid, id)...)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var exists int
			if tx.QueryRowContext(ctx2, s.q("SELECT 1 FROM gift_card_products WHERE restaurant_id = ? AND id = ? AND archived_at IS NULL"), rid, id).Scan(&exists) != nil {
				return nil, ErrNotFound
			}
		}
	}
	if _, err := tx.ExecContext(ctx2, s.q("DELETE FROM gift_card_product_menus WHERE product_id = ?"), id); err != nil {
		return nil, err
	}
	for _, m := range in.MenuIDs {
		if _, err := tx.ExecContext(ctx2, s.nq("INSERT IGNORE INTO gift_card_product_menus (product_id, menu_id) SELECT ?, id FROM menus WHERE id = ? AND restaurant_id = ?",
			"INSERT INTO gift_card_product_menus (product_id, menu_id) SELECT CAST(? AS bigint), id FROM menus WHERE id = ? AND restaurant_id = ? ON CONFLICT DO NOTHING"), id, m, rid); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx2, s.q("DELETE FROM gift_card_holiday_exceptions WHERE product_id = ?"), id); err != nil {
		return nil, err
	}
	for _, d := range in.HolidayExceptions {
		if isISODate(d) {
			if _, err := tx.ExecContext(ctx2, s.nq("INSERT IGNORE INTO gift_card_holiday_exceptions (product_id, date) VALUES (?, ?)",
				"INSERT INTO gift_card_holiday_exceptions (product_id, date) VALUES (?, ?) ON CONFLICT DO NOTHING"), id, d); err != nil {
				return nil, err
			}
		}
	}
	s.LogEvent(ctx2, tx, nil, nil, "product_saved", actor, `{"productId":`+padInt(id, 1)+`}`)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetProduct(ctx, rid, ProductFilter{ID: id})
}

func (s *Service) SetProductActive(ctx context.Context, rid int, id int64, active bool) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_card_products SET is_active = ? WHERE restaurant_id = ? AND id = ? AND archived_at IS NULL"), b2i(active), rid, id)
	return affected(res, err)
}

// ArchiveProduct soft-deletes: sold cards keep their product reference.
func (s *Service) ArchiveProduct(ctx context.Context, rid int, id int64) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_card_products SET archived_at = "+s.now()+", is_active = 0, slug = CONCAT(slug, '-archived-', id) WHERE restaurant_id = ? AND id = ? AND archived_at IS NULL"), rid, id)
	return affected(res, err)
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func isISODate(s string) bool {
	return len(s) == 10 && s[4] == '-' && s[7] == '-'
}

// IsNotFound reports domain or sql not-found errors.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) }
