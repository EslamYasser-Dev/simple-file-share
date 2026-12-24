package fs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	domainerrors "github.com/EslamYasser-Dev/simple-file-share/domain/errors"
	"github.com/EslamYasser-Dev/simple-file-share/domain/models"
)

func TestUserFileRepositoryCreateAndFind(t *testing.T) {
	repo := NewUserFileRepository(t.TempDir())

	user := &models.User{
		Username:     "alice",
		PasswordHash: "hash",
		IsAdmin:      true,
		CreatedAt:    time.Now().UTC().Truncate(time.Second),
	}
	if err := repo.CreateUser(user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	got, err := repo.FindByUsername("alice")
	if err != nil {
		t.Fatalf("FindByUsername: %v", err)
	}
	if got.Username != "alice" || !got.IsAdmin || got.PasswordHash != "hash" {
		t.Errorf("round-tripped user = %+v", got)
	}
}

func TestUserFileRepositoryDuplicate(t *testing.T) {
	repo := NewUserFileRepository(t.TempDir())
	user := &models.User{Username: "alice", PasswordHash: "hash", CreatedAt: time.Now()}

	if err := repo.CreateUser(user); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateUser(user); !errors.Is(err, domainerrors.ErrUserAlreadyExists) {
		t.Errorf("err = %v, want ErrUserAlreadyExists", err)
	}
}

func TestUserFileRepositoryMissing(t *testing.T) {
	repo := NewUserFileRepository(t.TempDir())

	if _, err := repo.FindByUsername("nobody"); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Errorf("err = %v, want ErrUserNotFound", err)
	}
	count, err := repo.CountUsers()
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("count = %d, want 0", count)
	}
}

func TestUserFileRepositoryPersists(t *testing.T) {
	dir := t.TempDir()
	first := NewUserFileRepository(dir)
	if err := first.CreateUser(&models.User{Username: "bob", PasswordHash: "h", Enabled: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	second := NewUserFileRepository(dir)
	users, err := second.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Username != "bob" {
		t.Errorf("reloaded users = %+v", users)
	}
}

func TestUserFileRepositoryQuotaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	repo := NewUserFileRepository(dir)
	if err := repo.CreateUser(&models.User{Username: "quota", PasswordHash: "h", Enabled: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	q, err := repo.GetQuotaBytes("quota")
	if err != nil || q != 0 {
		t.Fatalf("GetQuotaBytes() = %d, %v; want 0, nil", q, err)
	}

	const quota = 2 << 30
	if err := repo.SetQuotaBytes("quota", quota); err != nil {
		t.Fatal(err)
	}

	reloaded := NewUserFileRepository(dir)
	q, err = reloaded.GetQuotaBytes("quota")
	if err != nil {
		t.Fatal(err)
	}
	if q != quota {
		t.Errorf("GetQuotaBytes after reload = %d, want %d", q, quota)
	}
}

func TestUserFileRepositoryQuotaMissingUser(t *testing.T) {
	repo := NewUserFileRepository(t.TempDir())
	if _, err := repo.GetQuotaBytes("nobody"); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Errorf("GetQuotaBytes err = %v, want ErrUserNotFound", err)
	}
	if err := repo.SetQuotaBytes("nobody", 100); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Errorf("SetQuotaBytes err = %v, want ErrUserNotFound", err)
	}
}

func TestUserFileRepositoryCachedReadsTrackWrites(t *testing.T) {
	repo := NewUserFileRepository(t.TempDir())

	if _, err := repo.FindByUsername("nobody"); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Fatalf("FindByUsername before create = %v, want ErrUserNotFound", err)
	}
	if err := repo.CreateUser(&models.User{
		Username:    "alice",
		Enabled:     true,
		BackupCodes: []string{"original"},
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	got, err := repo.FindByUsername("alice")
	if err != nil {
		t.Fatal(err)
	}
	got.BackupCodes[0] = "changed outside repository"
	again, err := repo.FindByUsername("alice")
	if err != nil {
		t.Fatal(err)
	}
	if again.BackupCodes[0] != "original" {
		t.Fatalf("cached backup code was mutated through returned user: %q", again.BackupCodes[0])
	}

	again.Enabled = false
	if err := repo.UpdateUser(again, again.Username); err != nil {
		t.Fatal(err)
	}
	updated, err := repo.FindByUsername("alice")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled {
		t.Fatal("cached user did not reflect the update")
	}

	updated.Username = "alice-renamed"
	if err := repo.UpdateUser(updated, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.FindByUsername("alice"); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Fatalf("FindByUsername after rename = %v, want ErrUserNotFound", err)
	}
	if err := repo.SetQuotaBytes("alice-renamed", 123); err != nil {
		t.Fatal(err)
	}
	if quota, err := repo.GetQuotaBytes("alice-renamed"); err != nil || quota != 123 {
		t.Fatalf("GetQuotaBytes after cached update = %d, %v; want 123, nil", quota, err)
	}

	if err := repo.DeleteUser("alice-renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.FindByUsername("alice-renamed"); !errors.Is(err, domainerrors.ErrUserNotFound) {
		t.Fatalf("FindByUsername after delete = %v, want ErrUserNotFound", err)
	}
}

func BenchmarkUserFileRepositoryFindByUsername(b *testing.B) {
	root := b.TempDir()
	repo := NewUserFileRepository(root)
	enabled := true
	docs := make(map[string]userDocument, 1000)
	for i := 0; i < 1000; i++ {
		username := fmt.Sprintf("user-%04d", i)
		docs[username] = userDocument{Username: username, Enabled: &enabled}
	}
	if err := os.MkdirAll(filepath.Dir(repo.path), 0o700); err != nil {
		b.Fatal(err)
	}
	data, err := json.Marshal(docs)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(repo.path, data, 0o600); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.FindByUsername("user-0999"); err != nil {
			b.Fatal(err)
		}
	}
}
