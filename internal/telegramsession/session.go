// Package telegramsession защищает локальный файл MTProto и состояние повторных запросов.
package telegramsession

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gotd/td/tgerr"
)

var (
	ErrInvalidDirectory = errors.New("каталог сеанса Telegram должен иметь права 0700")
	ErrInvalidFile      = errors.New("нужен обычный файл сеанса Telegram с правами 0600")
	ErrRevoked          = errors.New("сеанс Telegram отозван или просрочен, войдите заново")
	ErrFloodWait        = errors.New("запросы Telegram временно ограничены")
	ErrUnavailable      = errors.New("сервис Telegram временно недоступен")
)

// CheckFile проверяет отдельный каталог и файл без перехода по ссылке на файл сеанса.
// При входе файл может отсутствовать, при сборе нужен непустой сеанс.
func CheckFile(path string, requireData bool) error {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0o700 {
		return ErrInvalidDirectory
	}
	file, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !requireData {
		return nil
	}
	if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0o600 || (requireData && file.Size() == 0) {
		return ErrInvalidFile
	}

	return nil
}

type Cooldown struct {
	mu    sync.Mutex
	until time.Time
}

// Blocked проверяется перед обращением к Telegram. Сбор с сайтов продолжает работать.
func (c *Cooldown) Blocked(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Before(c.until) {
		return fmt.Errorf("%w до %s", ErrFloodWait, c.until.UTC().Format(time.RFC3339))
	}

	return nil
}

// Report не переносит исходный ответ Telegram в сообщения заданий или журналы.
func (c *Cooldown) Report(err error, now time.Time) error {
	if wait, ok := tgerr.AsFloodWait(err); ok && wait > 0 {
		until := now.Add(wait)
		c.mu.Lock()
		if c.until.Before(until) {
			c.until = until
		}
		c.mu.Unlock()

		return c.Blocked(now)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrRevoked), tgerr.Is(err, "AUTH_KEY_UNREGISTERED", "AUTH_KEY_DUPLICATED", "SESSION_EXPIRED", "SESSION_REVOKED"):
		return ErrRevoked
	default:
		return ErrUnavailable
	}
}
