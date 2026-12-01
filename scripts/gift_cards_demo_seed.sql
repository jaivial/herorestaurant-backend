-- Coordination id: gift_cards_v1.demo_seed
-- QA local de Tarjetas Regalo (restaurant_id = 1). Idempotente: re-ejecutable.
-- Aplicar: mariadb -u$DB_USER -p$DB_PASSWORD $DB_NAME < scripts/gift_cards_demo_seed.sql
-- purchase_token: 01936f00-0000-7000-8000-00000000c0de
-- qr disponible:  01936f00-0000-7000-8000-000000000004 (VC-DEMO-0004)
-- qr usado:       01936f00-0000-7000-8000-000000000001 (VC-DEMO-0001)
-- qr caducado:    01936f00-0000-7000-8000-000000000003 (VC-DEMO-0003)
SET @rid = 1;
SET @tok = '01936f00-0000-7000-8000-00000000c0de';

-- Stripe Connect demo (fallback del backend sin BACKOFFICE_VAULT_KEY).
INSERT INTO restaurant_stripe_accounts (restaurant_id, account_id, charges_enabled, payouts_enabled, details_submitted)
VALUES (@rid, 'acct_demo', 1, 1, 1)
ON DUPLICATE KEY UPDATE account_id = 'acct_demo', charges_enabled = 1, payouts_enabled = 1, details_submitted = 1;

-- Limpieza de una ejecución anterior.
DELETE e FROM gift_card_events e JOIN gift_card_orders o ON o.id = e.order_id WHERE o.purchase_token = @tok;
DELETE e FROM gift_card_events e JOIN gift_cards c ON c.id = e.gift_card_id WHERE c.code LIKE 'VC-DEMO-%';
DELETE d FROM gift_card_deliveries d JOIN gift_card_orders o ON o.id = d.order_id WHERE o.purchase_token = @tok;
DELETE FROM gift_cards WHERE code LIKE 'VC-DEMO-%';
DELETE i FROM gift_card_order_items i JOIN gift_card_orders o ON o.id = i.order_id WHERE o.purchase_token = @tok;
DELETE FROM gift_card_orders WHERE purchase_token = @tok;
DELETE m FROM gift_card_product_menus m JOIN gift_card_products p ON p.id = m.product_id WHERE p.restaurant_id = @rid AND p.slug LIKE 'demo-%';
DELETE x FROM gift_card_holiday_exceptions x JOIN gift_card_products p ON p.id = x.product_id WHERE p.restaurant_id = @rid AND p.slug LIKE 'demo-%';
DELETE FROM gift_card_products WHERE restaurant_id = @rid AND slug LIKE 'demo-%';

-- 6 productos.
INSERT INTO gift_card_products (restaurant_id, name, slug, description, price_cents, people_per_card, validity_months, max_per_order, stock,
  allow_date_selection, require_date_selection, allow_holidays, conditions_md, image_url, seo_title, seo_description, seo_h1, is_active, sort_order) VALUES
(@rid, 'Menú Arrocero para 2', 'demo-menu-arrocero-2', 'Entrantes, arroz a elegir, postre y bebida para dos personas.', 4900, 2, 12, 10, NULL, 1, 0, 1,
 '- Válida 12 meses desde la compra.\n- Reserva previa obligatoria.\n- No canjeable por dinero.', '', 'Tarjeta regalo Menú Arrocero para 2', 'Regala un arroz en la Alquería.', 'Menú Arrocero para 2', 1, 1),
(@rid, 'Menú Arrocero para 4', 'demo-menu-arrocero-4', 'El menú arrocero completo para cuatro personas.', 9500, 4, 12, 10, NULL, 1, 0, 1,
 '- Válida 12 meses.\n- Reserva previa obligatoria.', '', 'Tarjeta regalo Menú Arrocero para 4', 'Arroz para cuatro.', 'Menú Arrocero para 4', 1, 2),
(@rid, 'Menú Fin de Semana para 2', 'demo-menu-fin-de-semana-2', 'Menú de sábado y domingo para dos.', 5900, 2, 6, 10, NULL, 1, 1, 0,
 '- Solo sábados y domingos.\n- No válida en festivos.', '', '', '', '', 1, 3),
(@rid, 'Menú de grupo para 6', 'demo-menu-grupo-6', 'Menú de grupo Level para seis personas.', 18000, 6, 12, 3, NULL, 1, 1, 1,
 '- Fecha obligatoria al comprar.', '', '', '', '', 1, 4),
(@rid, 'Experiencia San Valentín', 'demo-san-valentin', 'Cena especial para dos con cava.', 6900, 2, 3, 5, 20, 1, 1, 0,
 '- Válida del 1 al 28 de febrero.', '', '', '', '', 1, 5),
(@rid, 'Tarjeta regalo 1 persona', 'demo-una-persona', 'Menú del día para una persona.', 2500, 1, 12, 10, 0, 0, 0, 1,
 '- Agotada (stock 0) para QA.', '', '', '', '', 1, 6);

SET @p1 = (SELECT id FROM gift_card_products WHERE restaurant_id = @rid AND slug = 'demo-menu-arrocero-2');
SET @p2 = (SELECT id FROM gift_card_products WHERE restaurant_id = @rid AND slug = 'demo-menu-arrocero-4');
SET @p3 = (SELECT id FROM gift_card_products WHERE restaurant_id = @rid AND slug = 'demo-menu-fin-de-semana-2');
SET @p4 = (SELECT id FROM gift_card_products WHERE restaurant_id = @rid AND slug = 'demo-menu-grupo-6');
SET @p5 = (SELECT id FROM gift_card_products WHERE restaurant_id = @rid AND slug = 'demo-san-valentin');

-- Menús existentes (solo si existen en este restaurante).
INSERT IGNORE INTO gift_card_product_menus (product_id, menu_id)
SELECT p.pid, m.id FROM (SELECT @p1 AS pid, 1 AS mid UNION ALL SELECT @p2, 1 UNION ALL SELECT @p3, 6 UNION ALL SELECT @p4, 3 UNION ALL SELECT @p5, 4) p
JOIN menus m ON m.id = p.mid AND m.restaurant_id = @rid;
INSERT IGNORE INTO gift_card_holiday_exceptions (product_id, date) VALUES (@p3, '2026-12-08');

-- Pedido pagado: 3x arrocero 2 + 2x arrocero 4 + 1x grupo 6 = 6 tarjetas, 20 personas, 517,00 €.
INSERT INTO gift_card_orders (restaurant_id, purchase_token, buyer_name, buyer_email, buyer_phone, recipient_name, sender_name, dedication,
  send_to_recipient, recipient_email, people_total, total_cents, currency, status, stripe_session_id, stripe_payment_intent_id, paid_at, created_at)
VALUES (@rid, @tok, 'Laura Martínez', 'laura.qa@example.com', '+34600111222', 'Pablo', 'Laura', '¡Feliz cumpleaños! Disfruta de un buen arroz.',
  0, '', 20, 51700, 'EUR', 'paid', CONCAT('demo_', @tok), 'demo', NOW() - INTERVAL 20 DAY, NOW() - INTERVAL 20 DAY);
SET @oid = LAST_INSERT_ID();
INSERT INTO gift_card_order_items (order_id, product_id, quantity, unit_price_cents, people_per_card) VALUES
(@oid, @p1, 3, 4900, 2), (@oid, @p2, 2, 9500, 4), (@oid, @p4, 1, 18000, 6);

INSERT INTO gift_cards (order_id, restaurant_id, product_id, code, qr_token, redeemed, redeemed_at, voided, expires_at) VALUES
(@oid, @rid, @p1, 'VC-DEMO-0001', '01936f00-0000-7000-8000-000000000001', 1, NOW() - INTERVAL 2 HOUR, 0, NOW() + INTERVAL 11 MONTH),
(@oid, @rid, @p1, 'VC-DEMO-0002', '01936f00-0000-7000-8000-000000000002', 1, NOW() - INTERVAL 3 DAY, 0, NOW() + INTERVAL 11 MONTH),
(@oid, @rid, @p1, 'VC-DEMO-0003', '01936f00-0000-7000-8000-000000000003', 0, NULL, 0, NOW() - INTERVAL 1 DAY),
(@oid, @rid, @p2, 'VC-DEMO-0004', '01936f00-0000-7000-8000-000000000004', 0, NULL, 0, NOW() + INTERVAL 11 MONTH),
(@oid, @rid, @p2, 'VC-DEMO-0005', '01936f00-0000-7000-8000-000000000005', 0, NULL, 0, NOW() + INTERVAL 11 MONTH),
(@oid, @rid, @p4, 'VC-DEMO-0006', '01936f00-0000-7000-8000-000000000006', 0, NULL, 0, NOW() + INTERVAL 11 MONTH);

INSERT INTO gift_card_deliveries (order_id, channel, status, attempts, last_error, sent_at, next_attempt_at) VALUES
(@oid, 'email', 'sent', 1, '', NOW() - INTERVAL 20 DAY, NOW() + INTERVAL 10 YEAR),
(@oid, 'whatsapp', 'failed', 5, 'WhatsApp no configurado', NULL, NOW() + INTERVAL 10 YEAR);

INSERT INTO gift_card_events (gift_card_id, order_id, type, actor, payload, created_at) VALUES
(NULL, @oid, 'order_created', 'public', '{}', NOW() - INTERVAL 20 DAY),
(NULL, @oid, 'order_paid', 'stripe', '{}', NOW() - INTERVAL 20 DAY),
((SELECT id FROM gift_cards WHERE code = 'VC-DEMO-0002'), NULL, 'redeemed', 'bo:1', '{"reason":""}', NOW() - INTERVAL 3 DAY),
((SELECT id FROM gift_cards WHERE code = 'VC-DEMO-0001'), NULL, 'redeemed_override', 'bo:1', '{"reason":"Cliente sin reserva, mesa libre"}', NOW() - INTERVAL 2 HOUR);


-- QR PNG: sin Bunny en local se sirve desde el backend (GET /api/gift-cards/qr/{token}.png).
UPDATE gift_cards SET qr_image_url = CONCAT('/api/gift-cards/qr/', qr_token, '.png') WHERE code LIKE 'VC-DEMO-%' AND qr_image_url = '';
