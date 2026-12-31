-- Special menus: active dates of the menu and of its page.
-- Coordination id: special_menu_schedule_v1
--   backoffice configuracion ("Fechas del menú y de su página")
--     -> menus.special_schedule (JSON: menu_from, menu_until, page_from,
--        page_until, menu_off, page_off and the alternative content)
--     -> public menu payloads, booking validation and the served page
--
-- NULL (every existing row) keeps the menu exactly as before.
-- Rollback: ALTER TABLE menus DROP COLUMN special_schedule;

SET @col_exists := (
    SELECT COUNT(*) FROM information_schema.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'special_schedule'
);
SET @ddl := IF(@col_exists = 0, 'ALTER TABLE menus ADD COLUMN special_schedule JSON NULL', 'SELECT 1');
PREPARE stmt FROM @ddl;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
