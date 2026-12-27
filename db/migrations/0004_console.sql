BEGIN;

-- The console's backend. One row per message that reached the server, written
-- before any mail is attempted: a Resend outage must not lose what a visitor
-- typed, which is exactly what the Pages worker could not avoid.
CREATE TABLE console_messages (
    id UUID PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    name TEXT NOT NULL,
    email TEXT NOT NULL,
    body TEXT NOT NULL,
    lang TEXT NOT NULL,
    remote_addr TEXT,
    user_agent TEXT,
    delivery TEXT NOT NULL DEFAULT 'stored',
    delivery_error TEXT
);

CREATE INDEX console_messages_created_at_idx
    ON console_messages (created_at DESC);

COMMIT;
