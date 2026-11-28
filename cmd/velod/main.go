// Command velod is the VeloOS daemon (a "daemon" is a long-running background
// program). This file is the entry point: it reads command-line options, builds
// every service, connects them together and starts the web server.
//
// Usage:
//
//	velod init   # one-time setup: create the administrator account
//	velod check  # report whether this Linux host has everything VeloOS needs
//	velod version
//	velod        # run the console at http://127.0.0.1:8080
//
// Startup only touches velod's own data directory and connects to containerd.
// It never installs packages. Host networking changes (bridges such as velo0,
// VLAN interfaces, firewall/NAT rules) are made when a network is created or a
// container on a network starts, and are removed again when no longer needed.
//
// "Wiring" happens here and nowhere else: main creates the concrete services
// (containerd engine, Linux metrics collector, audit file) and hands them to the
// API. Other packages only depend on interfaces, which keeps them reusable and
// testable.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pktyagi1/veloos/internal/api"
	"github.com/pktyagi1/veloos/internal/audit"
	"github.com/pktyagi1/veloos/internal/auth"
	"github.com/pktyagi1/veloos/internal/host"
	"github.com/pktyagi1/veloos/internal/runtime"
	"github.com/pktyagi1/veloos/internal/version"
	"golang.org/x/term"
)

// main is kept tiny: all real work is in run(), which returns an error instead
// of exiting. That makes run() easy to call from tests.
func main() {
	// slog writes structured logs; the JSON format is easy for tools to parse.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("velod stopped", "error", err)
		os.Exit(1) // a non-zero exit code tells the shell/systemd something went wrong
	}
}

// run parses arguments, starts all services and blocks until shutdown.
func run(arguments []string, logger *slog.Logger) error {
	// Default data directory: ~/.config/veloos on most Linux systems. Services
	// often have no $HOME; they must pass -data-dir instead.
	defaultDirectory := ""
	if configDirectory, err := os.UserConfigDir(); err == nil {
		defaultDirectory = filepath.Join(configDirectory, "veloos")
	}

	// "velod init ..." is a separate sub-command.
	if len(arguments) > 0 && arguments[0] == "init" {
		return initialize(arguments[1:], defaultDirectory)
	}
	if len(arguments) > 0 && arguments[0] == "check" {
		return check(arguments[1:])
	}
	if len(arguments) == 1 && (arguments[0] == "version" || arguments[0] == "--version" || arguments[0] == "-version") {
		fmt.Fprintln(os.Stdout, "velod", version.Version)
		return nil
	}

	// ---- 1. Read command-line flags -------------------------------------
	// ContinueOnError makes Parse return an error instead of exiting the program.
	flags := flag.NewFlagSet("velod", flag.ContinueOnError)
	directory := flags.String("data-dir", defaultDirectory, "private directory for credentials, audit records and container logs")
	address := flags.String("listen", "127.0.0.1:8080", "IP address and port to serve on (remote binds require TLS)")
	tlsCert := flags.String("tls-cert", "", "TLS certificate PEM file (required for remote binds)")
	tlsKey := flags.String("tls-key", "", "TLS private key PEM file (required for remote binds)")
	allowedHosts := flags.String("allowed-hosts", "", "comma-separated Host names/IPs accepted by the API (required for remote binds)")
	socket := flags.String("containerd-socket", "/run/containerd/containerd.sock", "containerd v2 Unix socket")
	logMaxMiB := flags.Int64("log-max-size-mib", runtime.DefaultLogMaxBytes>>20, "per-file log rotation target in MiB (1-1024); not a strict quota")
	logFiles := flags.Int("log-files", runtime.DefaultLogFiles, "retained log files per container, including the active file (2-10)")
	subnet := flags.String("subnet", runtime.DefaultSubnet, "IPv4 subnet of the default network; only used when networks.json does not exist yet (change it later on the Networks page)")
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil // user asked for -h; help was already printed
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if *logMaxMiB < 1 || *logMaxMiB > 1024 || *logFiles < 2 || *logFiles > runtime.MaxLogFiles {
		return fmt.Errorf("log-max-size-mib must be 1-1024 and log-files must be 2-%d", runtime.MaxLogFiles)
	}
	tcpAddress, tlsConfig, accessPolicy, err := listenerConfiguration(*address, *tlsCert, *tlsKey, *allowedHosts)
	if err != nil {
		return err
	}

	// ---- 2. Prepare the data directory and load the administrator ---------
	dataDirectory, err := prepareDirectory(*directory)
	if err != nil {
		return err
	}
	authentication, err := loadAuthentication(filepath.Join(dataDirectory, "admin.json"))
	if err != nil {
		return err
	}

	// ctx is cancelled when the user presses Ctrl+C (SIGINT) or the system asks
	// the service to stop (SIGTERM). Cancelling it also cancels long-running
	// work such as image downloads and the supervisor. Containers keep running.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ---- 3. Prepare networking and connect to containerd ------------------
	logDirectory := filepath.Join(dataDirectory, "logs")
	if _, err := prepareDirectory(logDirectory); err != nil {
		return err
	}
	stateDirectory := filepath.Join(dataDirectory, "containers")
	if _, err := prepareDirectory(stateDirectory); err != nil {
		return err
	}
	storageDirectory := filepath.Join(dataDirectory, "storage")
	if _, err := prepareDirectory(storageDirectory); err != nil {
		return err
	}
	network, err := runtime.NewNetwork(runtime.DefaultNetworkConfig())
	if err != nil {
		// Not fatal: isolated containers still work, and containers on a
		// network get this reason as a clear error message.
		logger.Warn("container networking unavailable; run 'velod check' for details", "error", err)
		network = runtime.UnavailableNetwork{Reason: err}
	}
	engine, err := runtime.New(runtime.Config{
		Socket:          *socket,
		LogDirectory:    logDirectory,
		LogMaxBytes:     *logMaxMiB << 20,
		LogFiles:        *logFiles,
		StateDirectory:  stateDirectory,
		VolumeDirectory: storageDirectory,
		Network:         network,
		// networks.json holds the user's networks (virtual switches for containers).
		NetworkFile:   filepath.Join(dataDirectory, "networks.json"),
		DefaultSubnet: *subnet,
	})
	if err != nil {
		return err
	}
	// "defer" runs this when run() returns, so the connection is always closed.
	defer func() {
		if err := engine.Close(); err != nil {
			logger.Error("close containerd client", "error", err)
		}
	}()

	// Before the API can show it, finish removing any container whose deletion
	// a crash interrupted (see internal/runtime/containers.go).
	engine.RecoverInterruptedDeletions(ctx, logger)
	for _, problem := range engine.VolumeRecoveryProblems() {
		logger.Error("volume needs recovery; retry its resize or restart velod", "error", problem)
	}

	// The supervisor applies restart policies (see internal/runtime/supervisor.go).
	// Deferred functions run in reverse order, so this wait happens BEFORE the
	// containerd connection above is closed.
	supervisorDone := make(chan struct{})
	go func() {
		defer close(supervisorDone)
		engine.Supervise(ctx, logger)
	}()
	defer func() {
		stop() // make sure the supervisor's context is cancelled
		<-supervisorDone
	}()

	// ---- 4. Open the audit file -------------------------------------------
	// O_APPEND: always add to the end, never overwrite old records.
	// 0600: only the owner can read or write the file.
	auditRecorder, err := audit.OpenFile(
		filepath.Join(dataDirectory, "audit.jsonl"),
		audit.DefaultMaxBytes,
		audit.DefaultFileCount,
	)
	if err != nil {
		return err
	}
	defer func() {
		if err := auditRecorder.Close(); err != nil {
			logger.Error("close audit recorder", "error", err)
		}
	}()

	// ---- 5. Open the validated network listener ---------------------------
	listener, err := net.ListenTCP("tcp", tcpAddress)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	handler := api.NewWithPolicy(authentication, engine, host.LinuxCollector{Root: "/proc"}, auditRecorder, logger, accessPolicy)
	return serveConsole(ctx, listener, handler, tlsConfig, logger.With("data_dir", dataDirectory))
}

// serveConsole serves the validated listener until the daemon stops.
func serveConsole(ctx context.Context, listener net.Listener, handler http.Handler, tlsConfig *tls.Config, logger *slog.Logger) error {
	server := &http.Server{
		Handler:   handler,
		TLSConfig: tlsConfig,
		// Timeouts protect against slow or stuck clients holding connections open.
		// WriteTimeout is long because creating a container may download an image.
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 4 * time.Minute, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 * 1024,
		BaseContext:    func(net.Listener) context.Context { return ctx },
	}

	// Serve blocks, so run it in a goroutine (a lightweight concurrent function)
	// and receive its result through a channel.
	errorsChannel := make(chan error, 1)
	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
		go func() { errorsChannel <- server.ServeTLS(listener, "", "") }()
	} else {
		go func() { errorsChannel <- server.Serve(listener) }()
	}
	logger.Info("console listening", "version", version.Version, "url", scheme+"://"+listener.Addr().String(), "namespace", runtime.Namespace)

	select {
	case err := <-errorsChannel:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve console: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down; existing containers remain running")
		// Give in-flight requests up to 10 seconds to finish ("graceful" shutdown).
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownContext); err != nil {
			closeErr := server.Close() // force-close whatever is left
			return errors.Join(fmt.Errorf("graceful shutdown: %w", err), closeErr)
		}
		return nil
	}
}

func listenerConfiguration(address, certificatePath, keyPath, allowedHostValue string) (*net.TCPAddr, *tls.Config, api.AccessPolicy, error) {
	listenerAddress, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return nil, nil, api.AccessPolicy{}, fmt.Errorf("resolve listen address: %w", err)
	}
	if listenerAddress.IP == nil {
		return nil, nil, api.AccessPolicy{}, errors.New("listen address must resolve to an IP address")
	}
	if (certificatePath == "") != (keyPath == "") {
		return nil, nil, api.AccessPolicy{}, errors.New("both --tls-cert and --tls-key are required together")
	}
	hosts, err := parseAllowedHosts(allowedHostValue)
	if err != nil {
		return nil, nil, api.AccessPolicy{}, err
	}
	remote := !listenerAddress.IP.IsLoopback()
	if remote && certificatePath == "" {
		return nil, nil, api.AccessPolicy{}, errors.New("remote listen addresses require --tls-cert and --tls-key")
	}
	if remote && len(hosts) == 0 {
		return nil, nil, api.AccessPolicy{}, errors.New("remote listen addresses require at least one --allowed-hosts entry")
	}

	var config *tls.Config
	if certificatePath != "" {
		keyInfo, err := os.Lstat(keyPath)
		if err != nil {
			return nil, nil, api.AccessPolicy{}, fmt.Errorf("inspect TLS private key: %w", err)
		}
		if !keyInfo.Mode().IsRegular() || keyInfo.Mode()&os.ModeSymlink != 0 || keyInfo.Mode().Perm()&0o077 != 0 {
			return nil, nil, api.AccessPolicy{}, errors.New("TLS private key must be a regular file not accessible by other users")
		}
		certificateInfo, err := os.Lstat(certificatePath)
		if err != nil {
			return nil, nil, api.AccessPolicy{}, fmt.Errorf("inspect TLS certificate: %w", err)
		}
		if !certificateInfo.Mode().IsRegular() || certificateInfo.Mode()&os.ModeSymlink != 0 {
			return nil, nil, api.AccessPolicy{}, errors.New("TLS certificate must be a regular file")
		}
		pair, err := tls.LoadX509KeyPair(certificatePath, keyPath)
		if err != nil {
			return nil, nil, api.AccessPolicy{}, fmt.Errorf("load TLS certificate and key: %w", err)
		}
		if len(hosts) > 0 {
			leaf, err := x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return nil, nil, api.AccessPolicy{}, fmt.Errorf("parse TLS certificate: %w", err)
			}
			now := time.Now()
			if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
				return nil, nil, api.AccessPolicy{}, errors.New("TLS certificate is not currently valid")
			}
			for _, host := range hosts {
				if err := leaf.VerifyHostname(host); err != nil {
					return nil, nil, api.AccessPolicy{}, fmt.Errorf("TLS certificate does not cover allowed host %q: %w", host, err)
				}
			}
		}
		config = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	}
	return listenerAddress, config, api.AccessPolicy{AllowRemote: remote, AllowedHosts: hosts}, nil
}

func parseAllowedHosts(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	hosts := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		candidate := strings.TrimSpace(part)
		host, err := api.NormalizeAllowedHost(candidate)
		if err != nil {
			return nil, fmt.Errorf("invalid --allowed-hosts entry %q: %w", candidate, err)
		}
		if _, exists := seen[host]; exists {
			return nil, fmt.Errorf("duplicate --allowed-hosts entry %q", candidate)
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

// check implements `velod check`. It prints one line per check and returns an
// error (non-zero exit code) if anything essential is missing.
func check(arguments []string) error {
	flags := flag.NewFlagSet("velod check", flag.ContinueOnError)
	socket := flags.String("containerd-socket", "/run/containerd/containerd.sock", "containerd v2 Unix socket")
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	results := runtime.CheckHost(runtime.HostCheckConfig{ContainerdSocket: *socket})
	fmt.Fprint(os.Stdout, runtime.FormatCheckResults(results))
	for _, result := range results {
		if result.Status == runtime.CheckFail {
			return fmt.Errorf("host is not ready: fix the lines marked [fail] above")
		}
	}
	fmt.Fprintln(os.Stdout, "Host is ready for VeloOS.")
	return nil
}

// loadAuthentication reads admin.json (created by `velod init`) and returns an
// auth.Manager. It refuses files that other users could read, because the file
// contains the password hash.
func loadAuthentication(credentialPath string) (*auth.Manager, error) {
	// Lstat (unlike Stat) does not follow symbolic links, so a link pointing to
	// some other file is detected and rejected below.
	info, err := os.Lstat(credentialPath)
	if err != nil {
		return nil, fmt.Errorf("read administrator configuration; run velod init first: %w", err)
	}
	// Perm()&0077 != 0 means "group or others have some permission".
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("administrator configuration must be a regular owner-only file")
	}
	data, err := os.ReadFile(credentialPath)
	if err != nil {
		return nil, fmt.Errorf("read administrator configuration: %w", err)
	}
	var credential auth.Credential
	if err := json.Unmarshal(data, &credential); err != nil {
		return nil, fmt.Errorf("decode administrator configuration: %w", err)
	}
	return auth.NewManager(credential)
}

// initialize implements `velod init`. It creates the first administrator account.
// There are no default passwords: the user must choose one. The password is
// typed without being shown on screen (or read from a private file for scripts).
func initialize(arguments []string, defaultDirectory string) error {
	flags := flag.NewFlagSet("velod init", flag.ContinueOnError)
	directory := flags.String("data-dir", defaultDirectory, "private configuration directory")
	username := flags.String("username", "admin", "administrator username")
	passwordFile := flags.String("password-file", "", "owner-only password file for noninteractive setup; otherwise prompt securely")
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected initialization arguments")
	}
	dataDirectory, err := prepareDirectory(*directory)
	if err != nil {
		return err
	}

	// Never overwrite an existing account: that would let anyone with shell
	// access silently reset the administrator password.
	path := filepath.Join(dataDirectory, "admin.json")
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("administrator already initialized; refusing to overwrite credentials")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect administrator configuration: %w", err)
	}

	// Get the password, either from a file or by asking on the terminal.
	var password []byte
	if *passwordFile != "" {
		info, err := os.Lstat(*passwordFile)
		if err != nil {
			return fmt.Errorf("inspect password file: %w", err)
		}
		// 1026 = up to 1024 password bytes plus an optional "\r\n" line ending.
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1026 {
			return fmt.Errorf("password file must be a regular owner-only file containing at most 1024 password bytes and a newline")
		}
		password, err = os.ReadFile(*passwordFile)
		if err != nil {
			return fmt.Errorf("read password file: %w", err)
		}
		password = []byte(strings.TrimRight(string(password), "\r\n"))
	} else {
		// term.ReadPassword turns off echo, so the password is not shown on screen.
		fmt.Fprint(os.Stderr, "Administrator password (at least 12 characters): ")
		password, err = term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return fmt.Errorf("read password from terminal: %w", err)
		}
		fmt.Fprint(os.Stderr, "Confirm password: ")
		confirmation, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return fmt.Errorf("read password confirmation: %w", err)
		}
		if string(password) != string(confirmation) {
			return fmt.Errorf("passwords do not match")
		}
	}

	// Hash the password (the auth package also validates its length).
	credential, err := auth.NewCredential(*username, string(password))
	if err != nil {
		return err
	}

	// O_EXCL makes creation fail if the file appeared in the meantime, closing
	// the small gap between the existence check above and this write.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create administrator configuration: %w", err)
	}
	// Collect all three possible errors so none is lost.
	writeErr := json.NewEncoder(file).Encode(credential)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		// Remove a half-written file so the next `init` can try again cleanly.
		removeErr := os.Remove(path)
		return errors.Join(fmt.Errorf("persist administrator configuration: %w", err), removeErr)
	}
	_, err = fmt.Fprintf(os.Stdout, "Administrator initialized in %s. Start velod with the same -data-dir.\n", dataDirectory)
	return err
}

// prepareDirectory creates a directory (if missing) with owner-only permissions
// (0700) and returns its absolute path. It is reused for the data directory and
// the logs directory. It refuses symlinks and directories that other users can
// access, because they hold credentials and logs.
func prepareDirectory(path string) (string, error) {
	if path == "" {
		return "", errors.New("no default data directory ($HOME is not set); pass -data-dir")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve data directory: %w", err)
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return "", fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("data directory must be owner-only (mode 0700), not a symlink: %s", absolute)
	}
	return absolute, nil
}
