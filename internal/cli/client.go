// Package cli implements veloctl as a client of the same HTTP API as the
// console. It never opens containerd's socket or changes host configuration.
package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const sessionCookie = "veloos_session"

// Client deliberately has no automatic retries: repeating a timed-out create
// or restart could perform an administrator's operation twice.
type Client struct {
	server  string
	http    *http.Client
	tls     *tls.Config
	local   bool
	session savedSession
}

func validateServer(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("invalid server URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return "", errors.New("server must be an HTTP or HTTPS URL with an explicit port and no credentials, path, query or fragment")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	local := host == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme == "http" && !local {
		return "", errors.New("remote servers require HTTPS")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("server URL requires a port between 1 and 65535")
	}
	return u.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func newClient(server string, timeout time.Duration, session savedSession) *Client {
	return makeClient(server, timeout, session, nil)
}

func newClientWithCA(server string, timeout time.Duration, session savedSession, caPath string) (*Client, error) {
	var tlsConfig *tls.Config
	if caPath != "" {
		u, err := url.Parse(server)
		if err != nil || u.Scheme != "https" {
			return nil, errors.New("--server-ca requires an HTTPS server")
		}
		info, err := os.Stat(caPath)
		if err != nil {
			return nil, fmt.Errorf("inspect server CA file: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() > 1024*1024 {
			return nil, errors.New("server CA file must be a regular file no larger than 1 MiB")
		}
		data, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read server CA file: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("load system certificate authorities: %w", err)
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("server CA file contains no valid PEM certificates")
		}
		tlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return makeClient(server, timeout, session, tlsConfig), nil
}

func makeClient(server string, timeout time.Duration, session savedSession, tlsConfig *tls.Config) *Client {
	parsed, _ := url.Parse(server)
	host := ""
	if parsed != nil {
		host = parsed.Hostname()
	}
	ip := net.ParseIP(host)
	local := host == "localhost" || (ip != nil && ip.IsLoopback())
	// No environment proxy and no redirects: neither should ever receive a
	// local administrator's session or password.
	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			peer, ok := conn.RemoteAddr().(*net.TCPAddr)
			if !ok || (local && !peer.IP.IsLoopback()) || (!local && peer.IP.IsLoopback()) {
				_ = conn.Close()
				return nil, errors.New("refusing a loopback/non-loopback peer mismatch for the configured server")
			}
			return conn, nil
		},
	}
	return &Client{
		server: server, session: session, tls: tlsConfig, local: local,
		http: &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (c *Client) request(ctx context.Context, method, path string, input, output any) (*http.Response, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		if len(data) > 32*1024 {
			return nil, errors.New("request exceeds the API's 32 KiB limit")
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.server+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		request.Header.Set("Origin", c.server)
		request.Header.Set("X-CSRF-Token", c.session.CSRF)
	}
	if c.session.Cookie != "" {
		request.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.session.Cookie})
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%s %s failed: %w; if an operation was submitted, check its state before retrying", method, path, err)
	}
	defer response.Body.Close()
	const maxResponse = 8 * 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read API response: %w", err)
	}
	if len(data) > maxResponse {
		return nil, errors.New("API response exceeds 8 MiB")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if response.StatusCode == http.StatusUnauthorized && path != "/api/v1/auth/login" {
			return response, errors.New("session expired or invalid; run 'veloctl login' again")
		}
		if json.Unmarshal(data, &failure) == nil && failure.Error.Message != "" {
			return response, fmt.Errorf("API %s: %s", response.Status, failure.Error.Message)
		}
		return response, fmt.Errorf("API %s (expected a VeloOS JSON response)", response.Status)
	}
	if response.StatusCode == http.StatusNoContent {
		if output != nil {
			return response, errors.New("API returned no content where JSON was required")
		}
		return response, nil
	}
	if output == nil {
		return response, fmt.Errorf("API returned %s instead of 204 No Content; inspect the resource before retrying", response.Status)
	}
	if err := json.Unmarshal(data, output); err != nil {
		return response, fmt.Errorf("decode API response: %w", err)
	}
	return response, nil
}
