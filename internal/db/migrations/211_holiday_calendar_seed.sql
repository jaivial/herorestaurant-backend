-- Coordination id: gift_cards_v1.holidays
-- Festivos nacionales (ES), Comunitat Valenciana (CV, pendiente confirmar DOGV)
-- y fechas importantes 2026-2027. Globales (restaurant_id NULL).
INSERT INTO holiday_calendar (restaurant_id, scope, date, name) VALUES
(NULL,'ES','2026-01-01','Año Nuevo'),(NULL,'ES','2026-01-06','Epifanía del Señor'),
(NULL,'ES','2026-04-03','Viernes Santo'),(NULL,'ES','2026-05-01','Fiesta del Trabajo'),
(NULL,'ES','2026-08-15','Asunción de la Virgen'),(NULL,'ES','2026-10-12','Fiesta Nacional de España'),
(NULL,'ES','2026-11-01','Todos los Santos'),(NULL,'ES','2026-12-08','Inmaculada Concepción'),
(NULL,'ES','2026-12-25','Natividad del Señor'),
(NULL,'CV','2026-03-19','San José'),(NULL,'CV','2026-04-06','Lunes de Pascua'),
(NULL,'CV','2026-06-24','San Juan'),(NULL,'CV','2026-10-09','Día de la Comunitat Valenciana'),
(NULL,'ES','2027-01-01','Año Nuevo'),(NULL,'ES','2027-01-06','Epifanía del Señor'),
(NULL,'ES','2027-03-26','Viernes Santo'),(NULL,'ES','2027-05-01','Fiesta del Trabajo'),
(NULL,'ES','2027-08-15','Asunción de la Virgen'),(NULL,'ES','2027-10-12','Fiesta Nacional de España'),
(NULL,'ES','2027-11-01','Todos los Santos'),(NULL,'ES','2027-12-06','Día de la Constitución'),
(NULL,'ES','2027-12-08','Inmaculada Concepción'),(NULL,'ES','2027-12-25','Natividad del Señor'),
(NULL,'CV','2027-03-19','San José'),(NULL,'CV','2027-03-29','Lunes de Pascua'),
(NULL,'CV','2027-06-24','San Juan'),(NULL,'CV','2027-10-09','Día de la Comunitat Valenciana'),
(NULL,'IMPORTANT','2026-02-14','San Valentín'),(NULL,'IMPORTANT','2026-03-19','Día del Padre'),
(NULL,'IMPORTANT','2026-05-03','Día de la Madre'),(NULL,'IMPORTANT','2026-12-24','Nochebuena'),
(NULL,'IMPORTANT','2026-12-31','Nochevieja'),
(NULL,'IMPORTANT','2027-02-14','San Valentín'),(NULL,'IMPORTANT','2027-03-19','Día del Padre'),
(NULL,'IMPORTANT','2027-05-02','Día de la Madre'),(NULL,'IMPORTANT','2027-12-24','Nochebuena'),
(NULL,'IMPORTANT','2027-12-31','Nochevieja');

