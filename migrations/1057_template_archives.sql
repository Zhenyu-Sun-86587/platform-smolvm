CREATE TABLE IF NOT EXISTS archived_templates (
    template_id TEXT PRIMARY KEY REFERENCES templates(id)
);
CREATE VIEW available_templates AS SELECT * FROM templates
WHERE id NOT IN (SELECT template_id FROM archived_templates);

CREATE TABLE warm_pool_pauses (
    profile TEXT PRIMARY KEY
);

UPDATE warm_pool_slots SET preparation_started_ms = unixepoch()*1000
WHERE preparation_started_ms IS NULL;
