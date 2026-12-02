-- Coordination id: menu_local_intent_content_v1
-- Text of the local-intent block rendered above the dishes of a closed menu
-- (currently the weekend menu) and editable from the menu SEO panel. The nav
-- buttons stay in the template: only the heading, intro and conditions are
-- content.
--
-- The same migration seeds the menu composition in the existing seo_intro /
-- seo_faq fields (menu_seo_content_v1) for the daily and weekend menus: only
-- empty values are filled, so later editor changes are never overwritten.
SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_title');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_title VARCHAR(180) NULL AFTER seo_faq_english', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_title_english');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_title_english VARCHAR(180) NULL AFTER local_intent_title', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_text');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_text TEXT NULL AFTER local_intent_title_english', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_text_english');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_text_english TEXT NULL AFTER local_intent_text', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_conditions');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_conditions TEXT NULL AFTER local_intent_text_english', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

SET @column_exists := (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'menus' AND COLUMN_NAME = 'local_intent_conditions_english');
SET @sql := IF(@column_exists = 0, 'ALTER TABLE menus ADD COLUMN local_intent_conditions_english TEXT NULL AFTER local_intent_conditions', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;

UPDATE menus
SET local_intent_title = 'Dónde comer el fin de semana en Catarroja, cerca de Valencia',
    local_intent_title_english = 'Weekend lunch in Catarroja, near Valencia',
    local_intent_text = 'Ven a comer el sábado, domingo o festivo en Alquería Villa Carmen. El menú de fin de semana no tiene mínimo de comensales; para encargar arroz el mínimo es de 2 personas. Los menús de grupos son a partir de 6 personas y tienen sus propias condiciones.',
    local_intent_text_english = 'Join us for lunch on Saturday, Sunday or a holiday. The weekend menu has no minimum party size; rice orders are for at least 2 people. Group menus start at 6 people and have their own conditions.',
    local_intent_conditions = 'Consulta a continuación el precio vigente, los platos, las bebidas y los suplementos antes de reservar. Si vienes desde Valencia o visitas l’Albufera, estamos en Catarroja; comprueba la ruta y los horarios en Contacto.',
    local_intent_conditions_english = 'Check the current price, dishes, drinks and supplements below before booking. If you are coming from Valencia or visiting l’Albufera, we are in Catarroja; check directions and opening hours on Contact.'
WHERE seo_slug = 'menu-fin-de-semana'
  AND COALESCE(local_intent_title, '') = '';

UPDATE menus
SET seo_intro = 'El menú se compone de entrante, principal a elegir entre la sección de principales o arroces, y postre o café.',
    seo_intro_english = 'The menu includes a starter, a main course to choose from the mains or rice section, and dessert or coffee.',
    seo_faq = '¿Qué incluye el menú?
Entrante, principal a elegir entre principales o arroces, y postre o café.

¿Puedo elegir arroz como principal?
Sí. El principal puede elegirse entre la sección de principales o la de arroces, con los suplementos indicados en cada plato.',
    seo_faq_english = 'What does the menu include?
A starter, a main course to choose from the mains or rice section, and dessert or coffee.

Can I choose rice as my main course?
Yes. You can choose your main course from the mains or rice section, with any supplement shown on each dish.'
WHERE seo_slug IN ('menu-del-dia', 'menu-fin-de-semana')
  AND COALESCE(seo_intro, '') = ''
  AND COALESCE(seo_faq, '') = '';
