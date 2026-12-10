package telegramsession

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
)

func TestSessionFileRequiresPrivateRegularFile(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "telegram")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(directory, "telegram.session")
	if err := CheckFile(session, false); err != nil {
		t.Fatal("login cannot create a new session", err)
	}
	if err := CheckFile(session, true); !errors.Is(err, ErrInvalidFile) {
		t.Fatal("a missing session was treated as ready", err)
	}
	// #nosec G306 -- проверяем отклонение доступного группе файла в отдельном каталоге теста.
	if err := os.WriteFile(session, []byte("fixture"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := CheckFile(session, true); !errors.Is(err, ErrInvalidFile) {
		t.Fatal("a group-readable session was accepted", err)
	}
	if err := os.Chmod(session, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckFile(session, true); err != nil {
		t.Fatal("a private session was rejected", err)
	}
	link := filepath.Join(directory, "link.session")
	if err := os.Symlink(session, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckFile(link, true); !errors.Is(err, ErrInvalidFile) {
		t.Fatal("a symlink was accepted as a session", err)
	}
	// #nosec G302 -- проверяем отклонение открытого каталога с синтетическим файлом.
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckFile(session, true); !errors.Is(err, ErrInvalidDirectory) {
		t.Fatal("an open session directory was accepted", err)
	}
}

func TestFloodWaitStopsRequestsUntilTelegramAllowsThem(t *testing.T) {
	t.Parallel()
	var cooldown Cooldown
	now := time.Unix(100, 0).UTC()
	err := cooldown.Report(tgerr.New(420, "FLOOD_WAIT_45"), now)
	if !errors.Is(err, ErrFloodWait) || !errors.Is(cooldown.Blocked(now.Add(40*time.Second)), ErrFloodWait) {
		t.Fatalf("cooldown was not applied: %v", err)
	}
	if err = cooldown.Blocked(now.Add(45 * time.Second)); err != nil {
		t.Fatal("cooldown did not expire", err)
	}
}

func TestSessionErrorsDoNotExposeRemotePayload(t *testing.T) {
	t.Parallel()
	var cooldown Cooldown
	now := time.Unix(100, 0)
	if err := cooldown.Report(tgerr.New(401, "SESSION_REVOKED"), now); !errors.Is(err, ErrRevoked) {
		t.Fatal("expected safe reauthorization status", err)
	}
	if err := cooldown.Report(errors.New("fixture-private-value"), now); err == nil || strings.Contains(err.Error(), "fixture-private-value") {
		t.Fatal("remote details were exposed")
	}
}
