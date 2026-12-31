-- Coordination id: special_menu_schedule_v1 (PG twin of migration 218, apply by hand on prod PG)
-- Idempotent and additive: NULL keeps every existing menu exactly as before.
-- Rollback: ALTER TABLE menus DROP COLUMN IF EXISTS special_schedule;
ALTER TABLE menus ADD COLUMN IF NOT EXISTS special_schedule jsonb NULL;
