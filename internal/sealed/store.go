package sealed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

const (
	KeyName          = "sealed-key-v1"
	BlobDir          = "sealed-v1"
	TaskKeyName      = "task-env-key-v1"
	TaskBlobDir      = "task-env-v1"
	PlaintextTaskDir = "task-env"
	keySize          = 32
	format           = "SAE1"
)

var (
	ErrInvalidRef = errors.New("invalid sealed reference")
	ErrIntegrity  = errors.New("sealed material failed authentication")
)

// Ref identifies an immutable blob. The caller commits the reference alongside
// its own metadata after Put succeeds.
type Ref struct {
	SecretRef string `json:"secret_ref"`
	Version   int64  `json:"version"`
}

type Store struct {
	dir string
}

func New(stateDir string) *Store {
	return &Store{dir: filepath.Join(stateDir, "secrets")}
}

// Fingerprint returns an installation-specific retry fingerprint for a secret
// input. Callers can persist this digest without recording the input itself.
func (s *Store) Fingerprint(raw []byte) (string, error) {
	key, err := s.key(KeyName, true)
	if err != nil {
		return "", err
	}
	defer clear(key)
	derive := hmac.New(sha256.New, key)
	_, _ = derive.Write([]byte("SandboxSealedMutationFingerprint/1"))
	subkey := derive.Sum(nil)
	defer clear(subkey)
	mac := hmac.New(sha256.New, subkey)
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func (s *Store) Put(raw []byte) (Ref, error) {
	return s.PutVersion(1, raw)
}

func (s *Store) PutVersion(version int64, raw []byte) (Ref, error) {
	if version < 1 {
		return Ref{}, ErrInvalidRef
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Ref{}, err
	}
	ref := Ref{SecretRef: hex.EncodeToString(id[:]), Version: version}
	if err := s.put(KeyName, BlobDir, ref.SecretRef, ref.aad(), raw, false); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

func (s *Store) Open(ref Ref) ([]byte, error) {
	if !ref.Valid() {
		return nil, ErrInvalidRef
	}
	body, err := os.ReadFile(filepath.Join(s.dir, BlobDir, ref.SecretRef))
	if err != nil {
		return nil, err
	}
	key, err := s.key(KeyName, false)
	if err != nil {
		return nil, ErrIntegrity
	}
	defer clear(key)
	return OpenBlob(key, ref, body)
}

// OpenBlob authenticates a blob from an installation's recovery materials.
func OpenBlob(key []byte, ref Ref, body []byte) ([]byte, error) {
	if !ref.Valid() {
		return nil, ErrInvalidRef
	}
	return open(key, ref.aad(), body)
}

func (r Ref) Valid() bool {
	return r.Version > 0 && validID(r.SecretRef)
}

func (r Ref) aad() string {
	return r.SecretRef + ":" + strconv.FormatInt(r.Version, 10)
}

// TaskCipher preserves the installation key shared by existing Task, desktop
// and Worker lease callers. New consumers should use Put and Open.
func (s *Store) TaskCipher(create bool) (cipher.AEAD, error) {
	key, err := s.key(TaskKeyName, create)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return newAEAD(key)
}

func (s *Store) PutTaskEnv(raw []byte) (string, error) {
	hash := sha256.Sum256(raw)
	id := hex.EncodeToString(hash[:])
	if err := s.put(TaskKeyName, TaskBlobDir, id, id, raw, true); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) OpenTaskEnv(id string) ([]byte, error) {
	if !validID(id) {
		return nil, ErrInvalidRef
	}
	body, err := os.ReadFile(filepath.Join(s.dir, TaskBlobDir, id))
	if errors.Is(err, os.ErrNotExist) {
		raw, readErr := os.ReadFile(filepath.Join(s.dir, PlaintextTaskDir, id))
		if readErr != nil {
			return nil, readErr
		}
		verified, checkErr := CheckTaskEnv(id, raw)
		if checkErr != nil {
			return nil, checkErr
		}
		// Transparently re-seal verified historical task environments to SAE1.
		_, _ = s.PutTaskEnv(verified)
		return verified, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := s.key(TaskKeyName, false)
	if err != nil {
		return nil, ErrIntegrity
	}
	defer clear(key)
	return OpenTaskEnvBlob(key, id, body)
}

// OpenTaskEnvBlob reads the original SAE1 format, with the environment digest
// as authenticated data.
func OpenTaskEnvBlob(key []byte, id string, body []byte) ([]byte, error) {
	if !validID(id) {
		return nil, ErrInvalidRef
	}
	raw, err := open(key, id, body)
	if err != nil {
		return nil, err
	}
	return CheckTaskEnv(id, raw)
}

func CheckTaskEnv(id string, raw []byte) ([]byte, error) {
	hash := sha256.Sum256(raw)
	if hex.EncodeToString(hash[:]) != id {
		clear(raw)
		return nil, ErrIntegrity
	}
	return raw, nil
}

func validID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Store) put(keyName, dir, id, aad string, raw []byte, idempotent bool) error {
	body, err := s.encrypt(keyName, aad, raw)
	if err != nil {
		return err
	}
	return persist(filepath.Join(s.dir, dir), id, body, idempotent)
}

// EncryptRecord seals a database value under the installation key and its row identity.
func (s *Store) EncryptRecord(identity string, raw []byte) ([]byte, error) {
	return s.encrypt(KeyName, "record:"+identity, raw)
}

func (s *Store) DecryptRecord(identity string, body []byte) ([]byte, error) {
	key, err := s.key(KeyName, false)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return open(key, "record:"+identity, body)
}

func (s *Store) encrypt(keyName, aad string, raw []byte) ([]byte, error) {
	key, err := s.key(keyName, true)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(append([]byte(format), nonce...), nonce, raw, []byte(aad)), nil
}

func (s *Store) key(name string, create bool) ([]byte, error) {
	path := filepath.Join(s.dir, name)
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		var fresh [keySize]byte
		defer clear(fresh[:])
		if _, err := rand.Read(fresh[:]); err != nil {
			return nil, err
		}
		if err := persist(s.dir, name, fresh[:], true); err != nil {
			return nil, err
		}
		key, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != keySize {
		clear(key)
		return nil, fmt.Errorf("%w: invalid sealing key", ErrIntegrity)
	}
	return key, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, ErrIntegrity
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func open(key []byte, aad string, body []byte) ([]byte, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	nonceEnd := len(format) + aead.NonceSize()
	if len(body) < nonceEnd+aead.Overhead() || string(body[:len(format)]) != format {
		return nil, ErrIntegrity
	}
	raw, err := aead.Open(nil, body[len(format):nonceEnd], body[nonceEnd:], []byte(aad))
	if err != nil {
		return nil, ErrIntegrity
	}
	return raw, nil
}

func persist(dir, id string, raw []byte, idempotent bool) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	err = os.Link(f.Name(), filepath.Join(dir, id))
	if err != nil && !(idempotent && errors.Is(err, os.ErrExist)) {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
