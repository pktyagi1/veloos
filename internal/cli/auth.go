// This file implements CLI login, logout and session inspection.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

func (c *command) authentication(ctx context.Context, action string, args []string) error {
	fs := c.flags(action, action)
	var username *string
	var stdin *bool
	if action == "login" {
		username = fs.String("username", "admin", "administrator username")
		stdin = fs.Bool("password-stdin", false, "read password from standard input (never a command-line argument)")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s takes no positional arguments", action)
	}
	switch action {
	case "login":
		var password []byte
		if *stdin {
			var err error
			password, err = io.ReadAll(io.LimitReader(c.in, 1027))
			if err != nil {
				return fmt.Errorf("read password: %w", err)
			}
			password = []byte(strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r"))
		} else {
			file, ok := c.in.(*os.File)
			if !ok || !term.IsTerminal(int(file.Fd())) {
				return errors.New("login requires a terminal; use --password-stdin for automation")
			}
			fmt.Fprint(c.errOut, "Administrator password: ")
			var err error
			password, err = term.ReadPassword(int(file.Fd()))
			fmt.Fprintln(c.errOut)
			if err != nil {
				return fmt.Errorf("read password: %w", err)
			}
		}
		defer clear(password)
		if len(password) == 0 || len(password) > 1024 {
			return errors.New("password must be between 1 and 1024 bytes")
		}
		var result struct {
			Username string    `json:"username"`
			Role     string    `json:"role"`
			CSRF     string    `json:"csrf_token"`
			Expires  time.Time `json:"expires_at"`
		}
		// Never send the previous endpoint's cookie with new credentials.
		c.client.session = savedSession{}
		response, err := c.client.request(ctx, "POST", "/api/v1/auth/login", map[string]string{
			"username": *username, "password": string(password),
		}, &result)
		if err != nil {
			return err
		}
		var cookie string
		for _, item := range response.Cookies() {
			if item.Name == sessionCookie {
				cookie = item.Value
			}
		}
		if cookie == "" || result.CSRF == "" || result.Username == "" || !result.Expires.After(time.Now()) {
			return errors.New("login response is missing a valid session")
		}
		c.client.session = savedSession{
			Server: c.client.server, Cookie: cookie, CSRF: result.CSRF,
			Username: result.Username, Expires: result.Expires, CACertPath: c.caCertPath,
		}
		if err := saveSession(c.file, c.client.session); err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, revokeErr := c.client.request(cleanup, "POST", "/api/v1/auth/logout", nil, nil)
			return errors.Join(fmt.Errorf("persist login: %w", err), revokeErr)
		}
		return c.success("auth", "login", result.Username)
	case "logout":
		response, err := c.client.request(ctx, "POST", "/api/v1/auth/logout", nil, nil)
		if err != nil && (response == nil || response.StatusCode != 401) {
			return err
		}
		if removeErr := removeSession(c.file); removeErr != nil {
			return errors.Join(err, removeErr)
		}
		if err != nil {
			return fmt.Errorf("%w; removed expired local session", err)
		}
		return c.success("auth", "logout", c.session.Username)
	default:
		var result map[string]json.RawMessage
		if _, err := c.client.request(ctx, "GET", "/api/v1/auth/session", nil, &result); err != nil {
			return err
		}
		delete(result, "csrf_token")
		return c.writeJSON(result)
	}
}
