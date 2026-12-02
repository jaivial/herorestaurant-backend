-- Coordination id: menu_composition_copy_v1
-- PostgreSQL production counterpart of 214_menu_composition_copy.sql.
-- MySQL migrations do not run against the PostgreSQL production database.
UPDATE menus
SET seo_intro = 'Es un menú por persona: cada persona elige un entrante, un principal y, para finalizar, postre o café. El principal se puede elegir de la lista de principales o arroz de la lista de arroces. Los arroces solamente se servirán con reserva previa y mínimo 2 raciones de arroz. Máximo 1 variedad de arroz para mesas inferiores a 8 personas. Si se elige postre y café, se cobrará el importe del café.',
    seo_intro_english = 'The menu is per person: each guest chooses a starter, a main course and, to finish, dessert or coffee. For the main course, guests can choose from the mains list or rice from the rice list. Rice is only served with a prior reservation and a minimum of 2 portions of rice. For tables of fewer than 8 people, a maximum of 1 rice variety. If both dessert and coffee are chosen, the coffee is charged separately.',
    seo_faq = '¿Cómo funciona el menú?
Es un menú por persona: cada persona elige un entrante, un principal y, para finalizar, postre o café. El principal se puede elegir de la lista de principales o arroz de la lista de arroces. Los arroces solamente se servirán con reserva previa y mínimo 2 raciones de arroz. Máximo 1 variedad de arroz para mesas inferiores a 8 personas. Si se elige postre y café, se cobrará el importe del café.',
    seo_faq_english = 'How does the menu work?
The menu is per person: each guest chooses a starter, a main course and, to finish, dessert or coffee. For the main course, guests can choose from the mains list or rice from the rice list. Rice is only served with a prior reservation and a minimum of 2 portions of rice. For tables of fewer than 8 people, a maximum of 1 rice variety. If both dessert and coffee are chosen, the coffee is charged separately.'
WHERE seo_slug IN ('menu-del-dia', 'menu-fin-de-semana')
  AND seo_intro = 'El menú se compone de entrante, principal a elegir entre la sección de principales o arroces, y postre o café.';
