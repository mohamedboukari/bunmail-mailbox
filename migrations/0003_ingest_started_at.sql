-- Where the catch-up poll begins (issue #24).
--
-- A new installation starts with the mail that arrives from now on: BunMail
-- may hold months of older mail, and importing it is not the catch-up's job.
-- Every run goes back a little before last_received_at, and this column is what
-- keeps it from going back past the installation.
ALTER TABLE ingest_state
    -- The existing row gets the time of this migration.
    ADD COLUMN started_at timestamptz NOT NULL DEFAULT now();
