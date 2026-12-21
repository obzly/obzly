-- A shared saved view is shared with one organization, no longer with every
-- user of the instance. NULL: shared with nobody but its owner.
-- +goose Up
-- +goose StatementBegin
ALTER TABLE saved_views ADD COLUMN org_id UUID;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE saved_views
    ADD CONSTRAINT fk_saved_views_org_id
    FOREIGN KEY (org_id)
    REFERENCES organizations (id) ON DELETE SET NULL;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_saved_views_org_id ON saved_views (org_id) WHERE shared;
-- +goose StatementEnd

-- Existing shared views go to their owner's organization: Default first, as
-- it held every user when sharing meant the whole instance. An owner in no
-- organization counts as Default's, as the service does.
-- +goose StatementBegin
UPDATE saved_views v
SET org_id = COALESCE(
    (SELECT m.org_id
     FROM organization_memberships m
     JOIN organizations o ON o.id = m.org_id
     WHERE m.user_id = v.owner_id AND NOT m.suspended
     ORDER BY (o.slug = 'default') DESC, m.created_at, m.org_id
     LIMIT 1),
    CASE WHEN NOT EXISTS (SELECT 1 FROM organization_memberships m WHERE m.user_id = v.owner_id)
         THEN (SELECT id FROM organizations WHERE slug = 'default')
    END)
WHERE v.shared;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE saved_views DROP COLUMN org_id;
-- +goose StatementEnd
