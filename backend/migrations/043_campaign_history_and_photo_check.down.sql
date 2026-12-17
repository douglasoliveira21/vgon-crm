ALTER TABLE campaign_contact_messages DROP COLUMN IF EXISTS media_filename;
ALTER TABLE campaign_contact_messages DROP COLUMN IF EXISTS media_url;
ALTER TABLE campaign_contact_messages DROP COLUMN IF EXISTS content;
ALTER TABLE contacts DROP COLUMN IF EXISTS photo_checked_at;
