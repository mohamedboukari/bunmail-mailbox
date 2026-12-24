-- Accounts log in with app passwords only (issue #7).

-- Mail apps never use a main account password and there is no web page yet, so
-- nothing would check it. It comes back with the page that needs it.
ALTER TABLE users DROP COLUMN password_hash;

-- Nothing has written to app_passwords before this migration, so the new
-- column needs no default.
ALTER TABLE app_passwords
    -- The first group of the password. It is not secret: it finds the one row
    -- whose hash has to be checked. Hashing is slow on purpose, and without
    -- the label a login would hash once for every device of the user.
    ADD COLUMN label text NOT NULL,
    ADD CONSTRAINT app_passwords_label_format CHECK (label ~ '^[0-9a-hjkmnp-tv-z]{4}$'),
    ADD CONSTRAINT app_passwords_user_label_unique UNIQUE (user_id, label);

-- The unique constraint above starts with user_id too.
DROP INDEX app_passwords_user_id_idx;

-- Passwords are revoked by name, so a name means one live password. A revoked
-- one gives its name free, for example for a reinstalled phone.
CREATE UNIQUE INDEX app_passwords_live_name_unique
    ON app_passwords (user_id, name)
    WHERE revoked_at IS NULL;
