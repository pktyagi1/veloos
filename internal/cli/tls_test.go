package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestClientTrustsConfiguredServerCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ready":true}`))
	}))
	defer server.Close()
	caPath := writeServerCA(t, server)
	untrustedCAPath := writeUnrelatedCA(t)

	client, err := newClientWithCA(server.URL, time.Second, savedSession{}, caPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.http.CloseIdleConnections()
	var result struct {
		Ready bool `json:"ready"`
	}
	if _, err := client.request(context.Background(), http.MethodGet, "/health", nil, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Ready {
		t.Fatal("HTTPS response was not decoded")
	}
	untrustedClient, err := newClientWithCA(server.URL, time.Second, savedSession{}, untrustedCAPath)
	if err != nil {
		t.Fatal(err)
	}
	defer untrustedClient.http.CloseIdleConnections()
	if _, err := untrustedClient.request(context.Background(), http.MethodGet, "/health", nil, &result); err == nil {
		t.Fatal("server with an untrusted certificate was accepted")
	}
}

func TestClientRejectsInvalidServerCA(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad-ca.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newClientWithCA("https://server.example:8443", time.Second, savedSession{}, path); err == nil {
		t.Fatal("invalid CA file accepted")
	}
	if _, err := newClientWithCA("http://127.0.0.1:8080", time.Second, savedSession{}, path); err == nil {
		t.Fatal("CA file accepted for plaintext HTTP")
	}
}

func TestTerminalWebsocketUsesHTTPSCA(t *testing.T) {
	server := httptest.NewTLSServer(websocket.Handler(func(connection *websocket.Conn) {
		var message string
		if err := websocket.Message.Receive(connection, &message); err != nil {
			return
		}
		_ = websocket.Message.Send(connection, message)
	}))
	defer server.Close()
	caPath := writeServerCA(t, server)
	client, err := newClientWithCA(server.URL, time.Second, savedSession{}, caPath)
	if err != nil {
		t.Fatal(err)
	}

	location, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	location.Scheme = "wss"
	config, err := websocket.NewConfig(location.String(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	config.Dialer = &net.Dialer{Timeout: time.Second}
	connection, err := dialServerWebsocket(context.Background(), config, client.tls, true)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	const expected = "secure-terminal"
	if err := websocket.Message.Send(connection, expected); err != nil {
		t.Fatal(err)
	}
	var actual string
	if err := websocket.Message.Receive(connection, &actual); err != nil {
		t.Fatal(err)
	}
	if actual != expected {
		t.Fatalf("websocket echo = %q, want %q", actual, expected)
	}
}

func writeServerCA(t *testing.T, server *httptest.Server) string {
	t.Helper()
	certificate := server.TLS.Certificates[0].Certificate[0]
	path := filepath.Join(t.TempDir(), "server-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeUnrelatedCA(t *testing.T) string {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "unrelated test CA"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "unrelated-ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
