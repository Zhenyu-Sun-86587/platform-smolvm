CREATE TABLE create_volume_claims (
    volume_id TEXT PRIMARY KEY REFERENCES volumes(id),
    operation_id TEXT NOT NULL REFERENCES operations(id)
);

CREATE TABLE volume_mount_paths (
    attachment_id TEXT PRIMARY KEY REFERENCES volume_attachments(id),
    mount_path TEXT NOT NULL
);

CREATE TRIGGER release_create_volume_claims AFTER UPDATE OF state ON operations
WHEN NEW.kind='create' AND NEW.state IN ('succeeded','failed','cancelled')
BEGIN
    DELETE FROM create_volume_claims WHERE operation_id=NEW.id;
END;
