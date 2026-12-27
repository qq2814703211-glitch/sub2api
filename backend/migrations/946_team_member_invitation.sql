-- Match an acceptance retry to the membership created by that invitation.
-- A reusable link can have several recipients, while accepted_by only records the last.
ALTER TABLE team_members ADD COLUMN IF NOT EXISTS invitation_id BIGINT
    REFERENCES team_invitations(id) ON DELETE SET NULL;
