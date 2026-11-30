-- 212_seo_item_route_aliases.sql
-- Coordination id: seo_item_slug_repair_v1
--
-- Slugs antiguos de una ruta SEO de plato/vino. Cuando se repara un slug
-- (generado con el nombre a medio escribir: /platos/fide, /platos/elige...)
-- la URL antigua responde 301 al slug actual, o 410 si el plato ya no existe.

CREATE TABLE IF NOT EXISTS `seo_item_route_aliases` (
  `id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  `restaurant_id` INT NOT NULL,
  `entity_type` VARCHAR(16) NOT NULL,
  `slug` VARCHAR(160) NOT NULL,
  `route_id` BIGINT UNSIGNED NOT NULL,
  `created_at` DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uniq_seo_item_route_alias` (`restaurant_id`, `entity_type`, `slug`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
