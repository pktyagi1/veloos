// Tests for the velod command: first-time setup and data-directory safety.
// Run all Go tests with: go test ./...
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestExplicitInitialization checks that `velod init` creates an owner-only
// admin.json (hash, not password) from a password file, refuses to overwrite an
// existing account, and refuses remote serving without TLS.
func TestExplicitInitialization(t *testing.T) {
	parent := t.TempDir()
	passwordPath := filepath.Join(parent, "password")
	const password = "test-only-password-123"
	if err := os.WriteFile(passwordPath, []byte(password+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, "state")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	arguments := []string{"init", "-data-dir", directory, "-password-file", passwordPath}
	if err := run(arguments, logger); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "admin.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("credential permissions: info=%v error=%v", info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var credential map[string]any
	if err := json.Unmarshal(data, &credential); err != nil || credential["hash"] == password || credential["version"] != float64(1) {
		t.Fatalf("invalid stored credential: %v %v", credential, err)
	}
	if err := run(arguments, logger); err == nil {
		t.Fatal("existing credentials overwritten")
	}
	if err := run([]string{"-data-dir", directory, "-listen", "0.0.0.0:8080"}, logger); err == nil {
		t.Fatal("remote plaintext serving accepted")
	}
}

// Services such as systemd units run without $HOME; an explicit -data-dir
// must work there, and only the implicit default may fail.
func TestDataDirectoryWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	parent := t.TempDir()
	passwordPath := filepath.Join(parent, "password")
	if err := os.WriteFile(passwordPath, []byte("test-only-password-123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	directory := filepath.Join(parent, "state")
	if err := run([]string{"init", "-data-dir", directory, "-password-file", passwordPath}, logger); err != nil {
		t.Fatalf("explicit data directory without HOME: %v", err)
	}
	if err := run([]string{"init", "-password-file", passwordPath}, logger); err == nil || !strings.Contains(err.Error(), "-data-dir") {
		t.Fatalf("implicit data directory without HOME: %v", err)
	}
}

func TestListenerConfigurationRequiresTLSAndAllowedHostsRemotely(t *testing.T) {
	if _, _, _, err := listenerConfiguration("0.0.0.0:8443", "", "", ""); err == nil {
		t.Fatal("remote plaintext listener accepted")
	}
	if _, _, _, err := listenerConfiguration("0.0.0.0:8443", "cert.pem", "key.pem", "console.example"); err == nil {
		t.Fatal("missing TLS files accepted")
	}
	if _, _, _, err := listenerConfiguration("0.0.0.0:8443", "cert.pem", "key.pem", ""); err == nil {
		t.Fatal("remote listener without allowed hosts accepted")
	}
	if _, _, _, err := listenerConfiguration(":8443", "", "", ""); err == nil {
		t.Fatal("hostname listener accepted instead of a resolved IP address")
	}

	certificatePath, keyPath := writeTestCertificate(t, []string{"console.example"})
	address, config, policy, err := listenerConfiguration(
		"0.0.0.0:8443", certificatePath, keyPath, "Console.Example.",
	)
	if err != nil {
		t.Fatal(err)
	}
	if address.IP == nil || !address.IP.IsUnspecified() || config == nil ||
		config.MinVersion != tls.VersionTLS12 || !policy.AllowRemote ||
		len(policy.AllowedHosts) != 1 || policy.AllowedHosts[0] != "console.example" {
		t.Fatalf("unexpected listener configuration: address=%v tls=%+v policy=%+v", address, config, policy)
	}
	if _, _, _, err := listenerConfiguration("0.0.0.0:8443", certificatePath, keyPath, "other.example"); err == nil {
		t.Fatal("certificate without an allowed-host SAN accepted")
	}
}

func TestListenerConfigurationRejectsPubliclyReadableTLSKey(t *testing.T) {
	certificatePath, keyPath := writeTestCertificate(t, []string{"console.example"})
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := listenerConfiguration("127.0.0.1:8443", certificatePath, keyPath, "console.example"); err == nil {
		t.Fatal("publicly readable TLS key accepted")
	}
}

func TestServeConsoleHTTPS(t *testing.T) {
	certPath, keyPath := writeTestCertificate(t, []string{"127.0.0.1"})
	address, config, _, err := listenerConfiguration("127.0.0.1:0", certPath, keyPath, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	pemData, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemData) {
		t.Fatal("could not trust the test certificate")
	}
	listener, err := net.ListenTCP("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	go func() {
		done <- serveConsole(ctx, listener, handler, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			_ = listener.Close()
			t.Errorf("serve console: %v", err)
		}
	})

	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	response, err := client.Get("https://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("HTTPS console returned %d, want %d", response.StatusCode, http.StatusNoContent)
	}
}

func writeTestCertificate(t *testing.T, hosts []string) (string, string) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hosts[0]},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyData, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	certificatePath := filepath.Join(directory, "server.pem")
	keyPath := filepath.Join(directory, "server-key.pem")
	if err := os.WriteFile(certificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyData}), 0600); err != nil {
		t.Fatal(err)
	}
	return certificatePath, keyPath
}

// TestUnsafeDataDirectoryRejected checks that a data directory other users can
// access is refused, because it would expose credentials and logs.
func TestUnsafeDataDirectoryRejected(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "public")
	if err := os.Mkdir(directory, 0755); err != nil {
		t.Fatal(err)
	}

	if _, err := prepareDirectory(directory); err == nil {
		t.Fatal("public data directory accepted")
	}
}

// TestInvalidLogLimits rejects bad limits before credentials or host changes.
func TestInvalidLogLimits(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, args := range [][]string{
		{"-log-max-size-mib", "0"}, {"-log-max-size-mib", "-1"},
		{"-log-max-size-mib", "1025"}, {"-log-files", "1"}, {"-log-files", "11"},
	} {
		if err := run(args, logger); err == nil || !strings.Contains(err.Error(), "log-max-size-mib") {
			t.Errorf("%v: %v", args, err)
		}
	}
}
