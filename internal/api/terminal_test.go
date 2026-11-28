package api

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pktyagi1/veloos/internal/terminal"
	"golang.org/x/net/websocket"
)

func TestTerminalWebsocketRequiresCSRFAndUpgrade(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	cookie, csrf := signIn(t, handler)
	if response := request(handler, http.MethodGet, "/api/v1/containers/demo/terminal", "", cookie, ""); response.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status=%d body=%s", response.Code, response.Body)
	}
	if response := request(handler, http.MethodGet, "/api/v1/containers/demo/terminal?csrf="+csrf, "", cookie, ""); response.Code != http.StatusBadRequest {
		t.Fatalf("missing websocket upgrade status=%d body=%s", response.Code, response.Body)
	}
}

func TestTerminalWebsocketStreamsOutputAndExit(t *testing.T) {
	var records bytes.Buffer
	handler := testHandler(t, &testEngine{}, &records)
	cookie, csrf := signIn(t, handler)
	server := httptest.NewServer(handler)
	defer server.Close()

	location := "ws" + strings.TrimPrefix(server.URL, "http") +
		"/api/v1/containers/demo/terminal?csrf=" + csrf
	config, err := websocket.NewConfig(location, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	config.Header.Set("Cookie", cookie.String())
	conn, err := websocket.DialConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	start, err := terminal.EncodeStart(terminal.Start{Args: []string{"/bin/sh"}, Term: "xterm-256color", Width: 80, Height: 24})
	if err != nil {
		t.Fatal(err)
	}
	if err := websocket.Message.Send(conn, start); err != nil {
		t.Fatal(err)
	}
	if err := websocket.Message.Send(conn, terminal.EncodeMessage(terminal.TypeInput, "whoami\r")); err != nil {
		t.Fatal(err)
	}
	if err := websocket.Message.Send(conn, terminal.EncodeSize(120, 50)); err != nil {
		t.Fatal(err)
	}
	if err := websocket.Message.Send(conn, []byte{terminal.TypeCloseStdin}); err != nil {
		t.Fatal(err)
	}

	var output string
	for {
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			t.Fatalf("receive terminal frame: %v", err)
		}
		frame, err := terminal.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		switch frame.Type {
		case terminal.TypeOutput:
			output += string(frame.Data)
		case terminal.TypeExit:
			if output != "interactive:whoami\r 120x50 term=xterm-256color\n" || frame.Code != 0 {
				t.Fatalf("output=%q exit=%d", output, frame.Code)
			}
			if !strings.Contains(records.String(), `"action":"container.exec.tty"`) ||
				!strings.Contains(records.String(), `"outcome":"success"`) {
				t.Fatalf("terminal action was not audited: %s", records.String())
			}
			return
		case terminal.TypeError:
			t.Fatalf("terminal server error: %s", frame.Data)
		default:
			t.Fatalf("unexpected frame: %+v", frame)
		}
	}
}

func TestTerminalWebsocketAcceptsSameOriginHTTPS(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	cookie, csrf := signIn(t, handler)
	server := httptest.NewTLSServer(handler)
	defer server.Close()

	location := "wss" + strings.TrimPrefix(server.URL, "https") +
		"/api/v1/containers/demo/terminal?csrf=" + csrf
	config, err := websocket.NewConfig(location, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	config.TlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	config.Header.Set("Cookie", cookie.String())
	conn, err := websocket.DialConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := websocket.Message.Send(conn, []byte{0}); err != nil {
		t.Fatal(err)
	}
	var response []byte
	if err := websocket.Message.Receive(conn, &response); err != nil {
		t.Fatal(err)
	}
	frame, err := terminal.Decode(response)
	if err != nil || frame.Type != terminal.TypeError {
		t.Fatalf("invalid terminal protocol response: frame=%+v error=%v", frame, err)
	}
}

func TestTerminalWebsocketRejectsForeignOrigin(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	cookie, csrf := signIn(t, handler)
	server := httptest.NewServer(handler)
	defer server.Close()

	location := "ws" + strings.TrimPrefix(server.URL, "http") +
		"/api/v1/containers/demo/terminal?csrf=" + csrf
	config, err := websocket.NewConfig(location, "http://attacker.example")
	if err != nil {
		t.Fatal(err)
	}
	config.Header.Set("Cookie", cookie.String())
	if conn, err := websocket.DialConfig(config); err == nil {
		_ = conn.Close()
		t.Fatal("foreign-origin websocket was accepted")
	}
}

func TestTerminalStartRejectsUnknownFields(t *testing.T) {
	handler := testHandler(t, &testEngine{}, io.Discard)
	cookie, csrf := signIn(t, handler)
	server := httptest.NewServer(handler)
	defer server.Close()
	location := "ws" + strings.TrimPrefix(server.URL, "http") +
		"/api/v1/containers/demo/terminal?csrf=" + csrf
	config, err := websocket.NewConfig(location, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	config.Header.Set("Cookie", cookie.String())
	conn, err := websocket.DialConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := websocket.Message.Send(conn, append([]byte{terminal.TypeStart}, []byte(`{"args":["sh"],"width":80,"height":24,"unexpected":true}`)...)); err != nil {
		t.Fatal(err)
	}
	var response []byte
	if err := websocket.Message.Receive(conn, &response); err != nil {
		t.Fatal(err)
	}
	frame, err := terminal.Decode(response)
	if err != nil || frame.Type != terminal.TypeError || !strings.Contains(string(frame.Data), "unknown field") {
		t.Fatalf("frame=%+v err=%v", frame, err)
	}
}
