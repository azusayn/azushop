-- auth service.
CREATE TABLE users (
  id SERIAL PRIMARY KEY,
  username VARCHAR(255) NOT NULL,
  password_hash VARCHAR(255) NOT NULL,
  salt VARCHAR(255) NOT NULL,
  role VARCHAR(255) NOT NULL CHECK (role IN ('admin', 'merchant', 'customer'))
);
ALTER TABLE users ADD CONSTRAINT uq_users_username UNIQUE (username);

-- product service.
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TYPE product_status AS ENUM (
  'draft',
  'pending',
  'active',
  'offline'
);

CREATE TABLE products (
  id UUID PRIMARY KEY NOT NULL,
  product_name VARCHAR(255) NOT NULL,
  status product_status NOT NULL,
  seller_id INT NOT NULL,
  description text,
  -- use 1024 dims for bge m3 embedding model.
  embedding vector(1024),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_products_seller_id ON products(seller_id);
CREATE UNIQUE INDEX idx_products_seller_id_product_name ON products(seller_id, product_name);
CREATE INDEX idx_products_embedding ON products USING hnsw (embedding vector_cosine_ops);

CREATE TABLE skus (
  -- UUIDv7
  id UUID PRIMARY KEY NOT NULL, 
  product_id UUID NOT NULL,
  attrs JSONB,
  -- base64 data url.
  image_data TEXT,
  unit_price NUMERIC(10, 2) NOT NULL CHECK (unit_price >= 0),
  FOREIGN KEY (product_id) REFERENCES products(id) ON DELETE CASCADE
);

CREATE INDEX idx_skus_product_id ON skus(product_id);

-- inventory service. 
CREATE TABLE inventories (
  sku_id UUID NOT NULL PRIMARY KEY,
  stock_quantity BIGINT NOT NULL CHECK (stock_quantity >= 0),
  reserved_quantity BIGINT NOT NULL CHECK (reserved_quantity >= 0)
);

CREATE TYPE inventory_lock_status AS ENUM (
  'locked',
  'confirmed',
  'released'
);

CREATE TABLE inventory_locks (
  order_id BIGINT NOT NULL PRIMARY KEY,
  payload JSONB NOT NULL,
  status inventory_lock_status NOT NULL
);

-- order service.
CREATE TYPE order_status AS ENUM (
  'pending',
  'cancelled',
  'confirmed',
  'completed'
);

-- TODO(3): coupons & currency
-- currently use cny as default currency.
-- currency ref: https://docs.stripe.com/currencies#zero-decimal.
CREATE TABLE orders (
  id BIGSERIAL PRIMARY KEY,
  idempotency_key TEXT,
  user_id INT NOT NULL,
  -- subtotal without tax, TODO(3): this should be renamed to 'subtotal'.
  total NUMERIC(10, 2) NOT NULL,
  status order_status NOT NULL,
  order_items JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX uk_orders_idempotency_key ON orders(idempotency_key);

-- TODO(4): Debezium CDC.
-- pkg/outbox names the table "{service_name}_outbox".
CREATE TABLE order_outbox (
  id UUID NOT NULL,
  event_type VARCHAR(255) NOT NULL,
  payload JSON NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  retry_count INT NOT NULL DEFAULT 0,
  headers JSONB,
  next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  sent_at TIMESTAMPTZ
);

CREATE TABLE payment_outbox (
  id UUID NOT NULL,
  event_type VARCHAR(255) NOT NULL,
  payload JSON NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  retry_count INT NOT NULL DEFAULT 0,
  headers JSONB,
  next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  sent_at TIMESTAMPTZ
);

CREATE TABLE product_outbox (
  id UUID NOT NULL,
  event_type VARCHAR(255) NOT NULL,
  payload JSON NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  retry_count INT NOT NULL DEFAULT 0,
  headers JSONB,
  next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  sent_at TIMESTAMPTZ
);

CREATE TABLE inventory_outbox (
  id UUID NOT NULL,
  event_type VARCHAR(255) NOT NULL,
  payload JSON NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  retry_count INT NOT NULL DEFAULT 0,
  headers JSONB,
  next_retry_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  sent_at TIMESTAMPTZ
);

-- payment service.
CREATE TYPE payment_method AS ENUM (
  'stripe',
  'alipay',
  'wechat'
);

CREATE TYPE payment_status AS ENUM (
  'pending',
  'cancelled',
  'paid',
  'refunding',
  'refunded'
);

CREATE TABLE payments (
  id BIGSERIAL NOT NULL PRIMARY KEY,
  idempotency_key TEXT,
  -- id from payment provider.
  external_id TEXT NOT NULL,
  order_id BIGINT NOT NULL,
  user_id INT NOT NULL,
  method payment_method NOT NULL,
  status payment_status NOT NULL,
  amount_total DECIMAL(10, 2) NOT NULL CHECK (amount_total >= 0),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_payments_user_id ON payments(user_id);
CREATE UNIQUE INDEX idx_payments_external_id ON payments(external_id);
CREATE INDEX idx_payments_order_id ON payments(order_id);
CREATE UNIQUE INDEX uk_payments_idempotency_key ON payments(idempotency_key);
