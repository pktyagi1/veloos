package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The session is a bearer credential. Persist it privately, bind it to exactly
// one endpoint, and never persist the password used to obtain it.
type savedSession struct {
	Server     string    `json:"server"`
	Cookie     string    `json:"cookie"`
	CSRF       string    `json:"csrf_token"`
	Username   string    `json:"username"`
	Expires    time.Time `json:"expires_at"`
	CACertPath string    `json:"ca_cert_path,omitempty"`
}

func loadSession(path string) (savedSession, error) {
	var session savedSession
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return session, nil
	}
	if err != nil {
		return session, fmt.Errorf("inspect CLI session: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return session, errors.New("CLI session must be a regular private file (chmod 600); symbolic links are not allowed")
	}
	if info.Size() > 16*1024 {
		return session, errors.New("CLI session exceeds 16 KiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return session, fmt.Errorf("read CLI session: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return session, err
	}
	if !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0o077 != 0 {
		return session, errors.New("CLI session changed while opening; retry after checking its permissions")
	}
	data, err := io.ReadAll(io.LimitReader(file, 16*1024+1))
	if err != nil {
		return session, fmt.Errorf("read CLI session: %w", err)
	}
	if len(data) > 16*1024 {
		return session, errors.New("CLI session exceeds 16 KiB")
	}
	if err := json.Unmarshal(data, &session); err != nil {
		return session, fmt.Errorf("decode CLI session: %w", err)
	}
	server, err := validateServer(session.Server)
	if err != nil || server != session.Server || session.Cookie == "" || session.CSRF == "" || session.Expires.IsZero() ||
		len(session.CACertPath) > 4096 || (session.CACertPath != "" && !strings.HasPrefix(session.Server, "https://")) {
		return savedSession{}, errors.New("invalid CLI session; remove the session file and log in again")
	}
	return session, nil
}

func saveSession(path string, session savedSession) (result error) {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create CLI configuration directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("CLI session directory must be private (chmod 700) and must not be a symbolic link")
	}
	data, err := json.MarshalIndent(session, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".session-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("clean temporary session: %w", err))
		}
	}()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Sync(); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("save CLI session: %w", err)
	}
	return nil
}

func removeSession(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove CLI session: %w", err)
	}
	return nil
}
