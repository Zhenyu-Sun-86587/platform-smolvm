package sealed

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const bootEnvironmentDir = "boot-environment-v1"

func bootEnvironmentName(ref Ref) string {
	return strconv.FormatInt(ref.Version, 10) + "-" + ref.SecretRef
}

// PutBootEnvironment seals launch material in a separate, expiring spool. The
// expiry is part of the authenticated reference and the file name for reaping.
func (s *Store) PutBootEnvironment(raw []byte, now, expires time.Time) (Ref, error) {
	if !now.Before(expires) {
		return Ref{}, ErrInvalidRef
	}
	if err := s.ReapBootEnvironments(now); err != nil {
		return Ref{}, err
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Ref{}, err
	}
	ref := Ref{SecretRef: hex.EncodeToString(id[:]), Version: expires.UnixMilli()}
	err := s.put(KeyName, bootEnvironmentDir, bootEnvironmentName(ref), "boot-environment:"+ref.aad(), raw, false)
	return ref, err
}

func (s *Store) OpenBootEnvironment(ref Ref, now time.Time) ([]byte, error) {
	if !ref.Valid() || now.UnixMilli() >= ref.Version {
		return nil, ErrInvalidRef
	}
	body, err := os.ReadFile(filepath.Join(s.dir, bootEnvironmentDir, bootEnvironmentName(ref)))
	if err != nil {
		return nil, err
	}
	key, err := s.key(KeyName, false)
	if err != nil {
		return nil, ErrIntegrity
	}
	defer clear(key)
	return open(key, "boot-environment:"+ref.aad(), body)
}

func (s *Store) RemoveBootEnvironment(ref Ref) error {
	if !ref.Valid() {
		return ErrInvalidRef
	}
	err := os.Remove(filepath.Join(s.dir, bootEnvironmentDir, bootEnvironmentName(ref)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) ReapBootEnvironments(now time.Time) error {
	dir := filepath.Join(s.dir, bootEnvironmentDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		millis, id, _ := strings.Cut(entry.Name(), "-")
		expires, err := strconv.ParseInt(millis, 10, 64)
		if err != nil || !validID(id) || expires > now.UnixMilli() {
			continue
		}
		if err := s.RemoveBootEnvironment(Ref{SecretRef: id, Version: expires}); err != nil {
			return err
		}
	}
	return nil
}
