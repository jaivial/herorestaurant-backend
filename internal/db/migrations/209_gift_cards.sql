-- Coordination id: gift_cards_v1
-- Tarjetas regalo: productos, pedidos (Stripe Connect), tarjetas con QR,
-- envíos en cola y auditoría. Contrato: docs/gift-cards/CONTRACT.md.
CREATE TABLE IF NOT EXISTS restaurant_stripe_accounts (
    restaurant_id INT NOT NULL,
    account_id VARCHAR(64) NOT NULL DEFAULT '',
    charges_enabled TINYINT(1) NOT NULL DEFAULT 0,
    payouts_enabled TINYINT(1) NOT NULL DEFAULT 0,
    details_submitted TINYINT(1) NOT NULL DEFAULT 0,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (restaurant_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_products (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    restaurant_id INT NOT NULL,
    name VARCHAR(160) NOT NULL,
    slug VARCHAR(160) NOT NULL,
    description TEXT NULL,
    price_cents INT NOT NULL DEFAULT 0,
    currency CHAR(3) NOT NULL DEFAULT 'EUR',
    people_per_card INT NOT NULL DEFAULT 1,
    validity_months INT NOT NULL DEFAULT 12,
    max_per_order INT NOT NULL DEFAULT 10,
    stock INT NULL,
    allow_date_selection TINYINT(1) NOT NULL DEFAULT 0,
    require_date_selection TINYINT(1) NOT NULL DEFAULT 0,
    allow_holidays TINYINT(1) NOT NULL DEFAULT 1,
    conditions_md TEXT NULL,
    image_url VARCHAR(512) NOT NULL DEFAULT '',
    seo_title VARCHAR(200) NOT NULL DEFAULT '',
    seo_description VARCHAR(320) NOT NULL DEFAULT '',
    seo_h1 VARCHAR(200) NOT NULL DEFAULT '',
    canonical_url VARCHAR(512) NOT NULL DEFAULT '',
    og_image_url VARCHAR(512) NOT NULL DEFAULT '',
    noindex TINYINT(1) NOT NULL DEFAULT 0,
    jsonld_enabled TINYINT(1) NOT NULL DEFAULT 1,
    is_active TINYINT(1) NOT NULL DEFAULT 0,
    archived_at DATETIME NULL,
    sort_order INT NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_gift_card_products_slug (restaurant_id, slug),
    KEY idx_gift_card_products_active (restaurant_id, is_active, sort_order)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_product_menus (
    product_id BIGINT UNSIGNED NOT NULL,
    menu_id INT NOT NULL,
    PRIMARY KEY (product_id, menu_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_holiday_exceptions (
    product_id BIGINT UNSIGNED NOT NULL,
    date DATE NOT NULL,
    PRIMARY KEY (product_id, date)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS holiday_calendar (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    restaurant_id INT NULL,
    scope ENUM('ES','CV','LOCAL','IMPORTANT') NOT NULL,
    date DATE NOT NULL,
    name VARCHAR(160) NOT NULL,
    PRIMARY KEY (id),
    KEY idx_holiday_calendar_date (date, restaurant_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_orders (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    restaurant_id INT NOT NULL,
    purchase_token CHAR(36) NOT NULL,
    buyer_name VARCHAR(160) NOT NULL,
    buyer_email VARCHAR(255) NOT NULL,
    buyer_phone VARCHAR(32) NOT NULL DEFAULT '',
    recipient_name VARCHAR(160) NOT NULL DEFAULT '',
    sender_name VARCHAR(160) NOT NULL DEFAULT '',
    dedication VARCHAR(500) NOT NULL DEFAULT '',
    send_to_recipient TINYINT(1) NOT NULL DEFAULT 0,
    recipient_email VARCHAR(255) NOT NULL DEFAULT '',
    booking_date DATE NULL,
    booking_time VARCHAR(5) NULL,
    people_total INT NOT NULL DEFAULT 0,
    total_cents INT NOT NULL DEFAULT 0,
    currency CHAR(3) NOT NULL DEFAULT 'EUR',
    status ENUM('pending','paid','failed','refunded','partially_refunded') NOT NULL DEFAULT 'pending',
    stripe_session_id VARCHAR(255) NOT NULL DEFAULT '',
    stripe_payment_intent_id VARCHAR(255) NOT NULL DEFAULT '',
    receipt_pdf_url VARCHAR(512) NOT NULL DEFAULT '',
    cards_image_url VARCHAR(512) NOT NULL DEFAULT '',
    paid_at DATETIME NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_gift_card_orders_token (purchase_token),
    KEY idx_gift_card_orders_session (stripe_session_id),
    KEY idx_gift_card_orders_rest (restaurant_id, created_at),
    KEY idx_gift_card_orders_email (restaurant_id, buyer_email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_order_items (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    order_id BIGINT UNSIGNED NOT NULL,
    product_id BIGINT UNSIGNED NOT NULL,
    quantity INT NOT NULL,
    unit_price_cents INT NOT NULL,
    people_per_card INT NOT NULL,
    PRIMARY KEY (id),
    KEY idx_gift_card_order_items_order (order_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_cards (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    order_id BIGINT UNSIGNED NOT NULL,
    restaurant_id INT NOT NULL,
    product_id BIGINT UNSIGNED NOT NULL,
    code VARCHAR(16) NOT NULL,
    qr_token CHAR(36) NOT NULL,
    qr_image_url VARCHAR(512) NOT NULL DEFAULT '',
    redeemed TINYINT(1) NOT NULL DEFAULT 0,
    redeemed_at DATETIME NULL,
    redeemed_by_member_id BIGINT NULL,
    voided TINYINT(1) NOT NULL DEFAULT 0,
    expires_at DATETIME NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_gift_cards_code (code),
    UNIQUE KEY uq_gift_cards_qr (qr_token),
    KEY idx_gift_cards_order (order_id),
    KEY idx_gift_cards_rest (restaurant_id, redeemed, voided)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_deliveries (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    order_id BIGINT UNSIGNED NOT NULL,
    channel ENUM('email','whatsapp') NOT NULL,
    status ENUM('pending','sent','failed','retrying','read') NOT NULL DEFAULT 'pending',
    attempts INT NOT NULL DEFAULT 0,
    last_error VARCHAR(500) NOT NULL DEFAULT '',
    sent_at DATETIME NULL,
    next_attempt_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    KEY idx_gift_card_deliveries_order (order_id),
    KEY idx_gift_card_deliveries_queue (status, next_attempt_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gift_card_events (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    gift_card_id BIGINT UNSIGNED NULL,
    order_id BIGINT UNSIGNED NULL,
    type VARCHAR(64) NOT NULL,
    actor VARCHAR(120) NOT NULL DEFAULT '',
    payload JSON NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    KEY idx_gift_card_events_card (gift_card_id),
    KEY idx_gift_card_events_order (order_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

