ALTER TABLE machine_domains ADD COLUMN proxy_subdomains INTEGER NOT NULL DEFAULT 0 CHECK (proxy_subdomains IN (0,1));
