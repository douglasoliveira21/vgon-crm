-- What a person published or noted belongs to the company and stays when their
-- user is deleted; being required here made the deletion take it along.
ALTER TABLE internal_announcements ALTER COLUMN author_id DROP NOT NULL;
ALTER TABLE conversation_notes ALTER COLUMN user_id DROP NOT NULL;

-- The login ignores spaces and capitals, so these people could never get in.
UPDATE users u SET email = LOWER(TRIM(u.email))
WHERE u.email <> LOWER(TRIM(u.email))
  AND NOT EXISTS (
    SELECT 1 FROM users other WHERE other.id <> u.id AND LOWER(TRIM(other.email)) = LOWER(TRIM(u.email))
  );
