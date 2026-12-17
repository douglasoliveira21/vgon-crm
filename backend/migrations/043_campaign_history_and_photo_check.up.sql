-- What each recipient was sent, so it can be shown in the conversation.
ALTER TABLE campaign_contact_messages ADD COLUMN IF NOT EXISTS content TEXT;
ALTER TABLE campaign_contact_messages ADD COLUMN IF NOT EXISTS media_url TEXT;
ALTER TABLE campaign_contact_messages ADD COLUMN IF NOT EXISTS media_filename TEXT;

-- Looking for a photo is not a change to the contact, so it has its own date.
ALTER TABLE contacts ADD COLUMN IF NOT EXISTS photo_checked_at TIMESTAMP;
