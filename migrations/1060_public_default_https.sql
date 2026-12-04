ALTER TABLE machine_ingress ADD COLUMN https_public INTEGER NOT NULL DEFAULT 0 CHECK (https_public IN (0, 1));
