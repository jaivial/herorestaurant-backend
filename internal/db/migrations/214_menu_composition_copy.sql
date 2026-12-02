-- Coordination id: menu_composition_copy_v1
-- Replace the first, shorter composition seed with the approved explanation:
-- the menu is per person, the main can come from mains or rice, rice needs a
-- prior reservation and 2 portions minimum, tables under 8 get one rice
-- variety, and coffee is charged when dessert and coffee are both chosen.
-- Only rows that still carry the original seed are updated, so edits made from
-- the backoffice are preserved.
UPDATE menus
SET seo_intro = 'Es un menú por persona: cada persona elige un entrante, un principal y, para finalizar, postre o café. El principal se puede elegir de la lista de principales o arroz de la lista de arroces. Los arroces solamente se servirán con reserva previa y mínimo 2 raciones de arroz. Máximo 1 variedad de arroz para mesas inferiores a 8 personas. Si se elige postre y café, se cobrará el importe del café.',
    seo_intro_english = 'The menu is per person: each guest chooses a starter, a main course and, to finish, dessert or coffee. For the main course, guests can choose from the mains list or rice from the rice list. Rice is only served with a prior reservation and a minimum of 2 portions of rice. For tables of fewer than 8 people, a maximum of 1 rice variety. If both dessert and coffee are chosen, the coffee is charged separately.',
    seo_faq = '¿Cómo funciona el menú?
Es un menú por persona: cada persona elige un entrante, un principal y, para finalizar, postre o café. El principal se puede elegir de la lista de principales o arroz de la lista de arroces. Los arroces solamente se servirán con reserva previa y mínimo 2 raciones de arroz. Máximo 1 variedad de arroz para mesas inferiores a 8 personas. Si se elige postre y café, se cobrará el importe del café.',
    seo_faq_english = 'How does the menu work?
The menu is per person: each guest chooses a starter, a main course and, to finish, dessert or coffee. For the main course, guests can choose from the mains list or rice from the rice list. Rice is only served with a prior reservation and a minimum of 2 portions of rice. For tables of fewer than 8 people, a maximum of 1 rice variety. If both dessert and coffee are chosen, the coffee is charged separately.'
WHERE seo_slug IN ('menu-del-dia', 'menu-fin-de-semana')
  AND seo_intro = 'El menú se compone de entrante, principal a elegir entre la sección de principales o arroces, y postre o café.';
