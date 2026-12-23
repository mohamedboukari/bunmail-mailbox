-- Initial schema (issue #3, docs/plan.md section 5).
--
-- Rules that hold for every table:
--   * Everything a session can reach hangs off users.id, and store queries
--     filter on it.
--   * Every foreign key states what a delete does. Deleting a user removes
--     that user's passwords, mailboxes and message rows; a blob can never be
--     deleted while a message points to it.
--   * Message bytes are not here. message_blobs only describes a file in the
--     blob store (docs/decisions/0001-postgres-driver-and-migrations.md).

CREATE TABLE users (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Stored lowercase, so the unique constraint is also case-insensitive.
    address       text        NOT NULL UNIQUE,
    -- argon2id, encoded with its parameters and salt.
    password_hash text        NOT NULL,
    status        text        NOT NULL DEFAULT 'active',
    created_at    timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT users_address_lowercase CHECK (address = lower(address)),
    CONSTRAINT users_address_not_blank CHECK (address <> ''),
    CONSTRAINT users_status_known CHECK (status IN ('active', 'disabled'))
);

-- One password per device, because mail apps cannot do 2FA. A revoked
-- password keeps its row (revoked_at set), so its name stays in the history.
CREATE TABLE app_passwords (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id       bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name          text        NOT NULL,
    -- argon2id, like users.password_hash.
    password_hash text        NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_used_at  timestamptz,
    revoked_at    timestamptz,

    CONSTRAINT app_passwords_name_not_blank CHECK (name <> '')
);

-- Login reads every live password of one user.
CREATE INDEX app_passwords_user_id_idx ON app_passwords (user_id);

CREATE TABLE mailboxes (
    id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id        bigint      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name           text        NOT NULL,
    -- SPECIAL-USE attribute (RFC 6154) with its backslash, or NULL.
    special_use    text,
    -- UIDVALIDITY and UIDs are unsigned 32 bit numbers in IMAP, and never 0.
    uid_validity   bigint      NOT NULL,
    next_uid       bigint      NOT NULL DEFAULT 1,
    -- Highest MODSEQ handed out in this mailbox (CONDSTORE, phase 3). Kept
    -- from the start so it never has to be back-filled.
    highest_modseq bigint      NOT NULL DEFAULT 1,
    created_at     timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT mailboxes_user_name_unique UNIQUE (user_id, name),
    -- Target of the foreign key in messages, which proves that a message's
    -- user_id is the owner of its mailbox.
    CONSTRAINT mailboxes_id_user_unique UNIQUE (id, user_id),
    CONSTRAINT mailboxes_name_not_blank CHECK (name <> ''),
    -- INBOX is case-insensitive in IMAP (RFC 9051, section 5.1), so it is only
    -- ever stored in capitals and a user cannot hold both INBOX and Inbox.
    CONSTRAINT mailboxes_inbox_capitals CHECK (upper(name) <> 'INBOX' OR name = 'INBOX'),
    CONSTRAINT mailboxes_special_use_known CHECK (
        special_use IN ('\Sent', '\Drafts', '\Trash', '\Junk', '\Archive')
    ),
    CONSTRAINT mailboxes_uid_validity_range CHECK (uid_validity BETWEEN 1 AND 4294967295),
    CONSTRAINT mailboxes_next_uid_range CHECK (next_uid BETWEEN 1 AND 4294967295),
    CONSTRAINT mailboxes_highest_modseq_positive CHECK (highest_modseq >= 1)
);

-- A user has at most one mailbox per special use (one Sent, one Trash, ...).
CREATE UNIQUE INDEX mailboxes_user_special_use_unique
    ON mailboxes (user_id, special_use)
    WHERE special_use IS NOT NULL;

CREATE TABLE message_blobs (
    -- The raw digest (32 bytes), which is also the blob's identity: the same
    -- message stored twice is one row and one file.
    sha256      bytea       PRIMARY KEY,
    size        bigint      NOT NULL,
    -- Where the blob store keeps the bytes (a relative path for the disk
    -- store, an object key for S3 later).
    storage_key text        NOT NULL UNIQUE,
    created_at  timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT message_blobs_sha256_length CHECK (octet_length(sha256) = 32),
    CONSTRAINT message_blobs_size_not_negative CHECK (size >= 0),
    CONSTRAINT message_blobs_storage_key_not_blank CHECK (storage_key <> '')
);

CREATE TABLE messages (
    id                 bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Repeated from the mailbox on purpose: it lets every query filter on the
    -- authenticated user without a join, and it is what the per-user
    -- de-duplication below is unique on. The composite foreign key keeps it
    -- equal to the mailbox owner.
    user_id            bigint      NOT NULL,
    mailbox_id         bigint      NOT NULL,
    uid                bigint      NOT NULL,
    -- RESTRICT: the sweep can only remove a blob that no message uses.
    blob_id            bytea       NOT NULL REFERENCES message_blobs (sha256) ON DELETE RESTRICT,
    -- NULL for mail that did not come from BunMail (APPEND to Sent, Drafts).
    bunmail_inbound_id text,
    -- RFC822.SIZE, repeated from the blob so FETCH needs no join.
    size               bigint      NOT NULL,
    -- INTERNALDATE.
    internal_date      timestamptz NOT NULL,
    -- System flags with their backslash ('\Seen') and keywords ('$Forwarded').
    flags              text[]      NOT NULL DEFAULT '{}',
    modseq             bigint      NOT NULL,

    CONSTRAINT messages_mailbox_owner_fk FOREIGN KEY (mailbox_id, user_id)
        REFERENCES mailboxes (id, user_id) ON DELETE CASCADE,
    CONSTRAINT messages_mailbox_uid_unique UNIQUE (mailbox_id, uid),
    CONSTRAINT messages_uid_range CHECK (uid BETWEEN 1 AND 4294967295),
    CONSTRAINT messages_size_not_negative CHECK (size >= 0),
    CONSTRAINT messages_modseq_positive CHECK (modseq >= 1),
    CONSTRAINT messages_inbound_id_not_blank CHECK (bunmail_inbound_id <> '')
);

-- A retried webhook or the catch-up poll never stores the same BunMail
-- message twice for one user. Two users may both hold it (several
-- recipients), and rows without an inbound id are not compared.
CREATE UNIQUE INDEX messages_user_inbound_unique
    ON messages (user_id, bunmail_inbound_id)
    WHERE bunmail_inbound_id IS NOT NULL;

-- The blob sweep and the RESTRICT check both look messages up by blob.
CREATE INDEX messages_blob_id_idx ON messages (blob_id);

-- One row: how far the catch-up poll (#24) has read BunMail's inbound list.
-- The boolean primary key with its check is what limits the table to one row.
CREATE TABLE ingest_state (
    id               boolean     PRIMARY KEY DEFAULT true,
    -- received_at of the newest BunMail message already processed; NULL
    -- until the first run.
    last_received_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT ingest_state_single_row CHECK (id)
);

INSERT INTO ingest_state (id) VALUES (true);
