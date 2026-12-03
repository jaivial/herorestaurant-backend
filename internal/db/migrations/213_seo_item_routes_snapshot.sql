-- 213_seo_item_routes_snapshot.sql
-- Coordination id: seo_item_persistent_pages_v1
--
-- A dish or wine page never disappears. Each route keeps the last content it
-- published (snapshot_json), so the page still renders when the dish is
-- switched off, removed from its menu or deleted. name_key is the slug of the
-- name: a dish re-added to a menu (new row, same name) reuses its old page
-- instead of creating a new URL.

SET @c := (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'seo_item_routes' AND COLUMN_NAME = 'snapshot_json');
SET @sql := IF(@c = 0, 'ALTER TABLE seo_item_routes ADD COLUMN snapshot_json MEDIUMTEXT NULL, ADD COLUMN name_key VARCHAR(160) NULL', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
