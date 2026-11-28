// This file validates and runs authenticated, audited terminal websocket sessions.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/pktyagi1/veloos/internal/runtime"
	"github.com/pktyagi1/veloos/internal/terminal"
	"golang.org/x/net/websocket"
)

func (s *Server) execTerminal(w http.ResponseWriter, r *http.Request) {
	session := currentSession(r)
	if session.Role != "admin" {
		s.fail(w, r, http.StatusForbidden, "administrator role required")
		return
	}
	tokens := r.URL.Query()["csrf"]
	if len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(session.CSRF)) != 1 {
		s.fail(w, r, http.StatusForbidden, "invalid CSRF token")
		return
	}
	if !hasHeaderToken(r.Header.Values("Connection"), "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		s.fail(w, r, http.StatusBadRequest, "websocket upgrade required")
		return
	}
	websocket.Server{
		Handshake: func(config *websocket.Config, request *http.Request) error {
			origin, err := websocket.Origin(config, request)
			scheme := "http"
			if request.TLS != nil {
				scheme = "https"
			}
			if err != nil || origin == nil || origin.Scheme != scheme ||
				!strings.EqualFold(origin.Host, request.Host) || origin.User != nil ||
				origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
				return errors.New("same-origin websocket required")
			}
			return nil
		},
		Handler: func(conn *websocket.Conn) {
			s.runTerminalSession(conn, r, session.Username)
		},
	}.ServeHTTP(w, r)
}

func (s *Server) runTerminalSession(conn *websocket.Conn, r *http.Request, actor string) {
	conn.MaxPayloadBytes = terminal.MaxFrameBytes
	var raw []byte
	if err := websocket.Message.Receive(conn, &raw); err != nil {
		s.sendTerminalError(conn, fmt.Errorf("read terminal start: %w", err))
		return
	}
	frame, err := terminal.Decode(raw)
	if err != nil || frame.Type != terminal.TypeStart {
		s.sendTerminalError(conn, errors.New("first terminal frame must start a session"))
		return
	}
	var start terminal.Start
	decoder := json.NewDecoder(strings.NewReader(string(frame.Data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&start); err != nil {
		s.sendTerminalError(conn, fmt.Errorf("invalid terminal start: %w", err))
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		s.sendTerminalError(conn, errors.New("terminal start must contain one JSON object"))
		return
	}
	if err := runtime.ValidateExecArgs(start.Args); err != nil {
		s.sendTerminalError(conn, err)
		return
	}
	if err := runtime.ValidateTerminalType(start.Term); err != nil {
		s.sendTerminalError(conn, err)
		return
	}
	initial := runtime.TerminalSize{Width: start.Width, Height: start.Height}
	if initial.Width == 0 || initial.Width > 8192 || initial.Height == 0 || initial.Height > 8192 {
		s.sendTerminalError(conn, errors.New("terminal size must be between 1 and 8192 columns and rows"))
		return
	}
	id := r.PathValue("id")
	if err := s.audit.Write(actor, "container.exec.tty", id, "intent"); err != nil {
		s.sendTerminalError(conn, fmt.Errorf("record terminal action: %w", err))
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	stdin, input := io.Pipe()
	resizes := make(chan runtime.TerminalSize, 1)
	go readTerminalInput(ctx, conn, input, resizes, cancel)
	exitCode, runErr := s.runtime.ExecTerminal(ctx, id, start.Args, start.Term, stdin, terminalOutput{conn: conn, cancel: cancel}, initial, resizes)
	cancel()
	_ = stdin.Close()
	_ = input.Close()
	outcome := "success"
	if runErr != nil {
		outcome = "failure"
	}
	if auditErr := s.audit.Write(actor, "container.exec.tty", id, outcome); auditErr != nil {
		s.sendTerminalError(conn, fmt.Errorf("terminal outcome %s, but audit recording failed: %w", outcome, auditErr))
		return
	}
	if runErr != nil {
		s.sendTerminalError(conn, runErr)
		return
	}
	if err := websocket.Message.Send(conn, terminal.EncodeExit(exitCode)); err != nil {
		s.logger.Warn("write terminal exit status", "container", id, "error", err)
	}
}

func readTerminalInput(ctx context.Context, conn *websocket.Conn, stdin *io.PipeWriter, resizes chan runtime.TerminalSize, cancel context.CancelFunc) {
	defer stdin.Close()
	defer close(resizes)
	for {
		var raw []byte
		if err := websocket.Message.Receive(conn, &raw); err != nil {
			if ctx.Err() == nil {
				_ = stdin.CloseWithError(fmt.Errorf("read terminal input: %w", err))
				cancel()
			}
			return
		}
		frame, err := terminal.Decode(raw)
		if err != nil {
			_ = stdin.CloseWithError(err)
			cancel()
			return
		}
		switch frame.Type {
		case terminal.TypeInput:
			if _, err := stdin.Write(frame.Data); err != nil {
				cancel()
				return
			}
		case terminal.TypeResize:
			size := runtime.TerminalSize{Width: frame.Width, Height: frame.Height}
			select {
			case resizes <- size:
			default:
				select {
				case <-resizes:
				default:
				}
				select {
				case resizes <- size:
				default:
				}
			}
		case terminal.TypeCloseStdin:
			_ = stdin.Close()
		default:
			_ = stdin.CloseWithError(errors.New("invalid frame from terminal client"))
			cancel()
			return
		}
	}
}

type terminalOutput struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
}

func (w terminalOutput) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		chunkSize := len(data)
		if chunkSize > terminal.MaxFrameBytes-1 {
			chunkSize = terminal.MaxFrameBytes - 1
		}
		frame := terminal.EncodeMessage(terminal.TypeOutput, string(data[:chunkSize]))
		if err := websocket.Message.Send(w.conn, frame); err != nil {
			w.cancel()
			return written, err
		}
		written += chunkSize
		data = data[chunkSize:]
	}
	return written, nil
}

func (s *Server) sendTerminalError(conn *websocket.Conn, err error) {
	if sendErr := websocket.Message.Send(conn, terminal.EncodeMessage(terminal.TypeError, err.Error())); sendErr != nil {
		s.logger.Warn("write terminal error", "error", sendErr)
		return
	}
	if err := conn.Close(); err != nil {
		s.logger.Warn("close terminal websocket", "error", err)
	}
}

func hasHeaderToken(values []string, token string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
