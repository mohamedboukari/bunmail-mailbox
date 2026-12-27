-- The BunMail key each device sends with (issue #14).
--
-- Only the id of a key is here, never the key: BunMail shows it once and this
-- service passes it on. A row stays until BunMail has confirmed that the key is
-- revoked, so a key that must stop is not forgotten while BunMail is down.
CREATE TABLE sending_keys (
    bunmail_key_id  text        PRIMARY KEY,
    -- One key per device. NULL once the device is deleted or has a newer key.
    -- That is why this is no cascade: the row still has to say what to revoke.
    app_password_id bigint      UNIQUE REFERENCES app_passwords (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT sending_keys_id_not_blank CHECK (bunmail_key_id <> '')
);
