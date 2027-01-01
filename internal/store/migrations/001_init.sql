-- SnipScale initial PostgreSQL schema
-- Uses a dedicated sequence for collision-free Feistel+Base62 ID generation
-- and B-tree indexes tuned for high-read lookups & time-range analytics.

CREATE SEQUENCE IF NOT EXISTS links_code_seq
    START WITH 100001
    INCREMENT BY 1
    NO MINVALUE
    MAXVALUE 1099511627775 -- 2^40 - 1 (bijective 7-char Base62 ceiling)
    NO CYCLE;

CREATE TABLE IF NOT EXISTS links (
    id           BIGINT PRIMARY KEY DEFAULT nextval('links_code_seq'),
    short_code   VARCHAR(32)  NOT NULL UNIQUE,
    original_url TEXT         NOT NULL,
    is_custom    BOOLEAN      NOT NULL DEFAULT FALSE,
    click_count  BIGINT       NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    expires_at   TIMESTAMPTZ  NULL,
    CONSTRAINT chk_original_url_scheme CHECK (
        original_url LIKE 'http://%' OR original_url LIKE 'https://%'
    ),
    CONSTRAINT chk_short_code_nonempty CHECK (length(short_code) >= 3)
);

CREATE INDEX IF NOT EXISTS idx_links_created_at ON links (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_links_click_count ON links (click_count DESC);
CREATE INDEX IF NOT EXISTS idx_links_expires_at ON links (expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS click_events (
    id          BIGSERIAL    PRIMARY KEY,
    short_code  VARCHAR(32)  NOT NULL REFERENCES links(short_code) ON DELETE CASCADE,
    clicked_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    ip_hash     CHAR(16)     NOT NULL,
    referrer    VARCHAR(255) NOT NULL DEFAULT 'Direct',
    device_type VARCHAR(32)  NOT NULL DEFAULT 'Desktop',
    browser     VARCHAR(32)  NOT NULL DEFAULT 'Other',
    os          VARCHAR(32)  NOT NULL DEFAULT 'Other',
    cache_hit   BOOLEAN      NOT NULL DEFAULT FALSE
);

CREATE INDEX IF NOT EXISTS idx_clicks_code_time ON click_events (short_code, clicked_at DESC);
CREATE INDEX IF NOT EXISTS idx_clicks_time ON click_events (clicked_at DESC);
