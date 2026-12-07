// Package memoryuser provides a concurrency-safe in-memory UserCredentialRepository for tests.
package memoryuser

import (
	"fmt"
	"strings"
	"sync"

	"github.com/fan/controlhub/internal/model"
)

const (
	legacySHA256HexLen = 64
	hexDigits          = "0123456789abcdefABCDEF"
)

// Store is a concurrency-safe in-memory UserCredentialRepository for tests.
type Store struct {
	mu    sync.Mutex
	byID  map[uint64]*model.UserCredential
	roles map[string]struct{} // known role names for ChangeRole validation
}

// New returns a store seeded with copies of the given users.
// Zero AuthorizationVersion becomes 1. Callers must set IsActive explicitly.
func New(users ...model.UserCredential) *Store {
	s := &Store{
		byID:  make(map[uint64]*model.UserCredential, len(users)),
		roles: map[string]struct{}{"admin": {}, "editor": {}, "viewer": {}},
	}
	for _, u := range users {
		s.putLocked(cloneUser(u))
	}
	return s
}

// SeedActor inserts or replaces an active actor at Authorization Version 1.
func (s *Store) SeedActor(id uint64, role string) {
	s.SeedActorVersion(id, role, 1)
}

// SeedActorVersion sets role/active/version for test token helpers and returns
// the version embedded in the credential. Existing email and password hash are
// preserved so login tests keep working against the same store.
func (s *Store) SeedActorVersion(id uint64, role string, version uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version == 0 {
		version = 1
	}
	u := &model.UserCredential{
		ID:                   id,
		RoleName:             role,
		IsActive:             true,
		AuthorizationVersion: version,
	}
	if prev, ok := s.byID[id]; ok {
		u.Email = prev.Email
		u.PasswordHash = prev.PasswordHash
	}
	s.putLocked(u)
	return version
}

// Put replaces the full credential record (test helper).
func (s *Store) Put(u model.UserCredential) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(cloneUser(u))
}

func (s *Store) putLocked(u *model.UserCredential) {
	if u.AuthorizationVersion == 0 {
		u.AuthorizationVersion = 1
	}
	s.byID[u.ID] = u
	if u.RoleName != "" {
		s.roles[u.RoleName] = struct{}{}
	}
}

func (s *Store) FindByEmail(email string) (*model.UserCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := strings.ToLower(strings.TrimSpace(email))
	for _, u := range s.byID {
		if strings.ToLower(u.Email) == want {
			return cloneUser(*u), nil
		}
	}
	return nil, nil
}

func (s *Store) FindByID(id uint64) (*model.UserCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[id]
	if !ok {
		return nil, nil
	}
	return cloneUser(*u), nil
}

func (s *Store) ChangeRole(userID uint64, roleName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[userID]
	if !ok {
		return fmt.Errorf("user not found")
	}
	if _, known := s.roles[roleName]; !known {
		return fmt.Errorf("role not found")
	}
	u.RoleName = roleName
	u.AuthorizationVersion++
	return nil
}

func (s *Store) SetActive(userID uint64, active bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[userID]
	if !ok {
		return fmt.Errorf("user not found")
	}
	u.IsActive = active
	u.AuthorizationVersion++
	return nil
}

func (s *Store) UpdatePasswordHash(userID uint64, passwordHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[userID]
	if !ok {
		return fmt.Errorf("user not found")
	}
	u.PasswordHash = passwordHash
	u.AuthorizationVersion++
	return nil
}

// UpgradePasswordHash atomically replaces the password hash without bumping
// authorization_version, but only if the current hash matches expectedOldHash.
func (s *Store) UpgradePasswordHash(userID uint64, expectedOldHash, newPasswordHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.byID[userID]
	if !ok {
		return fmt.Errorf("user not found")
	}
	if u.PasswordHash != expectedOldHash {
		return fmt.Errorf("upgrade password hash: CAS failed — hash changed since read")
	}
	u.PasswordHash = newPasswordHash
	return nil
}

// CountLegacyHashUsers returns the number of users whose password hash is
// a legacy 64-char SHA-256 hex digest.
func (s *Store) CountLegacyHashUsers() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, u := range s.byID {
		if isLegacySHA256Hash(u.PasswordHash) {
			count++
		}
	}
	return count, nil
}

func isLegacySHA256Hash(storedHash string) bool {
	if len(storedHash) != legacySHA256HexLen {
		return false
	}
	for i := 0; i < legacySHA256HexLen; i++ {
		if !strings.ContainsRune(hexDigits, rune(storedHash[i])) {
			return false
		}
	}
	return true
}

func cloneUser(u model.UserCredential) *model.UserCredential {
	cp := u
	return &cp
}
