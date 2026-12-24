package fs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	domainerrors "github.com/EslamYasser-Dev/simple-file-share/domain/errors"
	"github.com/EslamYasser-Dev/simple-file-share/domain/models"
	"github.com/EslamYasser-Dev/simple-file-share/domain/ports"
)

// UserFileRepository persists user accounts as a JSON document under the
// storage root's metadata directory (`.file-share/users.json`), which the
// search index already skips. Reads use an in-memory cache; writes are atomic
// (temp file + rename) and refresh that cache under an in-process mutex.
type UserFileRepository struct {
	path   string
	mu     sync.RWMutex
	docs   map[string]userDocument
	loaded bool
}

var _ ports.UserRepository = (*UserFileRepository)(nil)

func NewUserFileRepository(rootDir string) *UserFileRepository {
	return &UserFileRepository{
		path: filepath.Join(rootDir, ".file-share", "users.json"),
	}
}

type userDocument struct {
	Username      string    `json:"username"`
	PasswordHash  string    `json:"passwordHash"`
	Role          string    `json:"role,omitempty"`
	IsAdmin       bool      `json:"isAdmin"`
	Enabled       *bool     `json:"enabled,omitempty"`
	QuotaBytes    int64     `json:"quotaBytes,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	OAuthProvider string    `json:"oauthProvider,omitempty"`
	OAuthSubject  string    `json:"oauthSubject,omitempty"`
	TOTPEnabled   bool      `json:"totpEnabled,omitempty"`
	TOTPSecret    string    `json:"totpSecret,omitempty"`
	BackupCodes   []string  `json:"backupCodes,omitempty"`
}

func (d userDocument) toUser() *models.User {
	enabled := true
	if d.Enabled != nil {
		enabled = *d.Enabled
	}
	u := &models.User{
		Username:      d.Username,
		PasswordHash:  d.PasswordHash,
		Role:          d.Role,
		IsAdmin:       d.IsAdmin,
		Enabled:       enabled,
		QuotaBytes:    d.QuotaBytes,
		CreatedAt:     d.CreatedAt,
		OAuthProvider: d.OAuthProvider,
		OAuthSubject:  d.OAuthSubject,
		TOTPEnabled:   d.TOTPEnabled,
		TOTPSecret:    d.TOTPSecret,
		BackupCodes:   append([]string(nil), d.BackupCodes...),
	}
	u.Normalize(nil)
	return u
}

func namedDoc(u *models.User) userDocument {
	enabled := u.Enabled
	// Accounts created before the Enabled field always had login; treat the
	// zero value only as disabled when Role was also explicitly managed.
	// CreateUser callers set Enabled=true explicitly for new accounts.
	return userDocument{
		Username:      u.Username,
		PasswordHash:  u.PasswordHash,
		Role:          u.Role,
		IsAdmin:       u.IsAdmin,
		Enabled:       &enabled,
		QuotaBytes:    u.QuotaBytes,
		CreatedAt:     u.CreatedAt,
		OAuthProvider: u.OAuthProvider,
		OAuthSubject:  u.OAuthSubject,
		TOTPEnabled:   u.TOTPEnabled,
		TOTPSecret:    u.TOTPSecret,
		BackupCodes:   append([]string(nil), u.BackupCodes...),
	}
}

func (r *UserFileRepository) CreateUser(user *models.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	docs, err := r.loadLocked()
	if err != nil {
		return err
	}
	if _, ok := docs[user.Username]; ok {
		return domainerrors.ErrUserAlreadyExists
	}

	stored := *user
	if stored.Role == "" {
		if stored.IsAdmin {
			stored.Role = models.RoleAdmin
		} else {
			stored.Role = models.RoleMember
		}
	}

	docs = cloneUserDocuments(docs)
	docs[user.Username] = namedDoc(&stored)
	return r.saveAndCacheLocked(docs)
}

func (r *UserFileRepository) FindByUsername(username string) (*models.User, error) {
	if err := r.ensureLoaded(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	doc, ok := r.docs[username]
	if !ok {
		return nil, domainerrors.ErrUserNotFound
	}
	return doc.toUser(), nil
}

func (r *UserFileRepository) FindByOAuth(provider, subject string) (*models.User, error) {
	if provider == "" || subject == "" {
		return nil, domainerrors.ErrUserNotFound
	}
	if err := r.ensureLoaded(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, doc := range r.docs {
		if doc.OAuthProvider == provider && doc.OAuthSubject == subject {
			return doc.toUser(), nil
		}
	}
	return nil, domainerrors.ErrUserNotFound
}

func (r *UserFileRepository) ListUsers() ([]*models.User, error) {
	if err := r.ensureLoaded(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	users := make([]*models.User, 0, len(r.docs))
	for _, doc := range r.docs {
		users = append(users, doc.toUser())
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Username < users[j].Username })
	return users, nil
}

func (r *UserFileRepository) CountUsers() (int, error) {
	if err := r.ensureLoaded(); err != nil {
		return 0, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.docs), nil
}

func (r *UserFileRepository) GetQuotaBytes(username string) (int64, error) {
	if err := r.ensureLoaded(); err != nil {
		return 0, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	doc, ok := r.docs[username]
	if !ok {
		return 0, domainerrors.ErrUserNotFound
	}
	return doc.QuotaBytes, nil
}

func (r *UserFileRepository) SetQuotaBytes(username string, quotaBytes int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	docs, err := r.loadLocked()
	if err != nil {
		return err
	}
	docs = cloneUserDocuments(docs)
	doc, ok := docs[username]
	if !ok {
		return domainerrors.ErrUserNotFound
	}
	doc.QuotaBytes = quotaBytes
	docs[username] = doc
	return r.saveAndCacheLocked(docs)
}

func (r *UserFileRepository) UpdateUser(user *models.User, oldUsername string) error {
	if user == nil || user.Username == "" {
		return domainerrors.ErrUserNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	docs, err := r.loadLocked()
	if err != nil {
		return err
	}
	if oldUsername == "" {
		oldUsername = user.Username
	}
	if _, ok := docs[oldUsername]; !ok {
		return domainerrors.ErrUserNotFound
	}
	if user.Username != oldUsername {
		if _, exists := docs[user.Username]; exists {
			return domainerrors.ErrUserAlreadyExists
		}
	}
	docs = cloneUserDocuments(docs)
	if user.Username != oldUsername {
		delete(docs, oldUsername)
	}
	docs[user.Username] = namedDoc(user)
	return r.saveAndCacheLocked(docs)
}

func (r *UserFileRepository) DeleteUser(username string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	docs, err := r.loadLocked()
	if err != nil {
		return err
	}
	if _, ok := docs[username]; !ok {
		return domainerrors.ErrUserNotFound
	}
	docs = cloneUserDocuments(docs)
	delete(docs, username)
	return r.saveAndCacheLocked(docs)
}

func (r *UserFileRepository) loadLocked() (map[string]userDocument, error) {
	if r.loaded {
		return r.docs, nil
	}

	data, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		r.docs = map[string]userDocument{}
		r.loaded = true
		return r.docs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read users file: %w", err)
	}

	var docs map[string]userDocument
	if err := json.Unmarshal(data, &docs); err != nil {
		return nil, fmt.Errorf("parse users file: %w", err)
	}
	if docs == nil {
		docs = map[string]userDocument{}
	}
	r.docs = docs
	r.loaded = true
	return r.docs, nil
}

func (r *UserFileRepository) ensureLoaded() error {
	r.mu.RLock()
	loaded := r.loaded
	r.mu.RUnlock()
	if loaded {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.loadLocked()
	return err
}

func (r *UserFileRepository) saveAndCacheLocked(docs map[string]userDocument) error {
	if err := r.saveLocked(docs); err != nil {
		return err
	}
	r.docs = docs
	r.loaded = true
	return nil
}

func cloneUserDocuments(docs map[string]userDocument) map[string]userDocument {
	cloned := make(map[string]userDocument, len(docs))
	for username, doc := range docs {
		doc.BackupCodes = append([]string(nil), doc.BackupCodes...)
		cloned[username] = doc
	}
	return cloned
}

func (r *UserFileRepository) saveLocked(docs map[string]userDocument) error {
	if err := os.MkdirAll(filepath.Dir(r.path), storageDirPerm); err != nil {
		return fmt.Errorf("create users dir: %w", err)
	}

	data, err := json.MarshalIndent(docs, "", "  ")
	if err != nil {
		return fmt.Errorf("encode users: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(r.path), ".users-*.tmp")
	if err != nil {
		return fmt.Errorf("create users temp file: %w", err)
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write users temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync users temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close users temp file: %w", err)
	}
	if err := os.Rename(tmp.Name(), r.path); err != nil {
		return fmt.Errorf("replace users file: %w", err)
	}
	return nil
}
