-- A verified image digest has the same uncompressed size before its first boot.
ALTER TABLE templates ADD COLUMN root_disk_bytes INTEGER CHECK(root_disk_bytes>0);
