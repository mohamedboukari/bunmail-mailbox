-- What was already ingested, per user (issue #34).
--
-- The unique index on messages (user_id, bunmail_inbound_id) only stops a
-- second copy while the first one still exists. Once the user permanently
-- deletes a message its row is gone, and a late webhook retry or a catch-up
-- run (#24) over the same period would store it again: deleted mail would come
-- back. This table remembers the message after its row is gone.
--
--   * The row is written in the same transaction as the messages row.
--   * Deleting a message does not touch it, on purpose: there is no foreign
--     key to messages.
--   * Rows are kept until the user is deleted. They are small, and any
--     cleanup by age could forget a message that a later catch-up still sees.
CREATE TABLE ingested_messages (
    user_id            bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    bunmail_inbound_id text        NOT NULL,
    ingested_at        timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (user_id, bunmail_inbound_id),
    CONSTRAINT ingested_messages_inbound_id_not_blank CHECK (bunmail_inbound_id <> '')
);
