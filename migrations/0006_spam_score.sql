-- What the spam check said about a message (issue #21).
--
-- NULL when it was not checked: the check is off or did not answer, or the
-- message did not come from BunMail. Which folder it went to is not repeated
-- here, because the user may move it.
ALTER TABLE messages ADD COLUMN spam_score double precision;
