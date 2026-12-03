-- Coordination id: seo_item_persistent_pages_v1 (PG twin of migration 213, apply by hand on prod PG)
-- Idempotent.
ALTER TABLE seo_item_routes ADD COLUMN IF NOT EXISTS snapshot_json text NULL;
ALTER TABLE seo_item_routes ADD COLUMN IF NOT EXISTS name_key varchar(160) NULL;
