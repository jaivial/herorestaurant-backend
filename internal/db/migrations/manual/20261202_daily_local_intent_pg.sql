-- PostgreSQL production counterpart of 215_daily_local_intent.sql.
-- Coordination id: menu_local_intent_content_v1
-- Daily menu gets its own local-intent block (adapted from the weekend one),
-- and the "how the menu works" text lives only in the FAQ accordion: the
-- intro seeded by 214 is cleared so it is not shown twice. Only seeded values
-- are touched; backoffice edits are preserved.
UPDATE menus
SET local_intent_title = 'Dónde comer entre semana en Catarroja, cerca de Valencia',
    local_intent_title_english = 'Weekday lunch in Catarroja, near Valencia',
    local_intent_text = 'Ven a comer entre semana en Alquería Villa Carmen, excepto fines de semana y festivos. El menú del día no tiene mínimo de comensales; para encargar arroz el mínimo es de 2 raciones. Los menús de grupos son a partir de 6 personas y tienen sus propias condiciones.',
    local_intent_text_english = 'Join us for a weekday lunch at Alquería Villa Carmen, except weekends and holidays. The daily menu has no minimum party size; rice orders are for at least 2 portions. Group menus start at 6 people and have their own conditions.',
    local_intent_conditions = 'Consulta a continuación el precio vigente, los platos, las bebidas y los suplementos antes de reservar. Si vienes desde Valencia o visitas l’Albufera, estamos en Catarroja; comprueba la ruta y los horarios en Contacto.',
    local_intent_conditions_english = 'Check the current price, dishes, drinks and supplements below before booking. If you are coming from Valencia or visiting l’Albufera, we are in Catarroja; check directions and opening hours on Contact.'
WHERE seo_slug = 'menu-del-dia'
  AND COALESCE(local_intent_title, '') = '';

UPDATE menus
SET seo_intro = '', seo_intro_english = ''
WHERE seo_slug IN ('menu-del-dia', 'menu-fin-de-semana')
  AND seo_intro LIKE 'Es un menú por persona:%';
