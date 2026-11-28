package config

import "sandbox-platform/internal/storage"

func (c Config) SiloArchiveProvider() (*storage.Provider, error) {
	if c.Storage.Silo == nil {
		return nil, nil
	}
	return storage.NewS3(*c.Storage.Silo)
}
