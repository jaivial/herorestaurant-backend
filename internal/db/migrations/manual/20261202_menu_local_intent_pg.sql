-- Coordination id: menu_local_intent_content_v1
-- PostgreSQL production counterpart of 213_menu_local_intent_content.sql.
-- MySQL migrations do not run against the PostgreSQL production database, so
-- this file is applied manually before deploying the backend image.
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_title VARCHAR(180);
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_title_english VARCHAR(180);
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_text TEXT;
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_text_english TEXT;
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_conditions TEXT;
ALTER TABLE menus ADD COLUMN IF NOT EXISTS local_intent_conditions_english TEXT;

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
