// Command lamplighter is the Lamplighter service. The magpie-lamplighter
// plugin starts it from Magpie's plugin host; see docs/architecture.md.
//
// Usage:
//
//	lamplighter -listen 127.0.0.1:8317
//
// It serves the page, the API and the plugin host's tool calls on -listen,
// which must be a loopback address. Every API request there carries the
// API token, which changes with each process: the page gets it in its
// HTML, the plugin host from the file api-token in the data directory.
// The optional public
// listener at public_listen in the configuration serves them behind
// admin_key and /mcp behind mcp_key. It keeps its configuration, state and
// history in the data directory, and reaches Magpie at MAGPIE_ADDR.
//
// Only one process uses a data directory: a second one waits for the
// instance lock before it reads anything there or listens on any port.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/engine"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/magpie"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
	"github.com/PosvdM/magpie-lamplighter/internal/server"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// lockFile is the instance lock in the data directory.
const lockFile = "instance.lock"

// tokenFile in the data directory holds the API token of the process that
// holds the instance lock; the plugin host reads it for its tool calls
// (tokenPath in npm/lamplighter.js).
const tokenFile = "api-token"

// lockRetry is how often a process that waits for the instance lock tries
// again. Tests shorten it.
var lockRetry = time.Second

func main() {
	listen := flag.String("listen", "127.0.0.1:8317", "internal listener address, on loopback")
	dataDir := flag.String("data-dir", "", "data directory (default: LAMPLIGHTER_DATA_DIR, else lamplighter under XDG_STATE_HOME)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	setupLog(os.Stderr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, *listen, *dataDir, magpie.FromEnv())
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

// setupLog has the standard logger write to w. Every log line, those of
// package log and net/http included, leaves out emails, credentials and
// URL parameters (redact.Writer).
func setupLog(w io.Writer) {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("lamplighter: ")
	log.SetOutput(redact.Writer(w))
}

// run serves until ctx ends. It takes the instance lock of the data
// directory first, waiting while another process holds it, and only then
// reads the configuration and the state and opens the listeners: a second
// process, such as a plugin host that Magpie starts for a command line
// like plugin update, must not answer on its port or act on files that
// the running process still writes.
func run(ctx context.Context, listen, dataDir string, h host.Host) error {
	if err := checkListen(listen); err != nil {
		return err
	}
	if dataDir == "" {
		dir, err := config.DataDir()
		if err != nil {
			return err
		}
		dataDir = dir
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	lock, err := lockDataDir(ctx, dataDir)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Release()

	cfgStore, cfg, parseErr := config.Open(filepath.Join(dataDir, config.FileName))
	if cfgStore == nil {
		// The file exists but does not parse. Keep it for the user to fix
		// and run on the defaults without saving over it.
		return fmt.Errorf("%w; fix or remove the file", parseErr)
	}
	// The token is in the file before the listener accepts a connection:
	// a tool call that reads the file once the port answers gets this
	// process's token.
	token := server.NewToken()
	if err := writeToken(filepath.Join(dataDir, tokenFile), token); err != nil {
		return fmt.Errorf("write the API token: %w", err)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	if !loopback(ln.Addr()) {
		ln.Close()
		return fmt.Errorf("-listen %s is bound to %s, not a loopback address", listen, ln.Addr())
	}
	e := engine.New(engine.Options{Host: h, Version: version, DataDir: dataDir})
	srv := server.New(cfgStore, cfg, nil, e, version, token)
	httpServer := newInternalServer(srv.Handler())
	srv.Start()
	log.Printf("%s listening on %s, data in %s", version, ln.Addr(), dataDir)

	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(ln) }()
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	shutdown(srv, httpServer)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// shutdownTimeout bounds how long the internal listener waits for its
// requests on the way out. Tests shorten it.
var shutdownTimeout = 5 * time.Second

// shutdown stops srv first, so that the requests of both listeners stop
// waiting for the engine and no configuration is written after it
// returns (see server.Server.Shutdown), then closes the internal
// listener, closing the connections of the requests still running after
// shutdownTimeout. The caller releases the instance lock after it.
func shutdown(srv *server.Server, httpServer *http.Server) {
	srv.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if httpServer.Shutdown(ctx) != nil {
		_ = httpServer.Close()
	}
}

// internalWriteTimeout bounds how long a request on the internal listener
// may take, from reading its header to the end of the response. It is
// longer than the longest request: a tool call takes up to 50 seconds
// (server.toolTimeout), and refresh_quotas through /api/tools ends with
// it. An action of the page (POST /api/refresh, /api/ignite) can wait up
// to 3 minutes for the background loop (engine.commandTimeout), so the
// timeout is above that too.
const internalWriteTimeout = 200 * time.Second

// newInternalServer returns the HTTP server of the internal listener.
func newInternalServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      internalWriteTimeout,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// tokenRenameWait bounds how long writeToken tries to rename the new token
// over the old one, and tokenRenameRetry is how often it tries. Tests
// shorten them.
var (
	tokenRenameWait  = 5 * time.Second
	tokenRenameRetry = 50 * time.Millisecond
)

// writeToken replaces the file at path with token, readable only by the
// user (mode 0600; Windows has no such bits, and the default data
// directory under LOCALAPPDATA is the user's own). It writes a temporary
// file in the same directory and renames it over path, so that a reader
// sees the old token or the new one, never a part of it.
//
// On Windows renaming over a file that another process has open can fail
// with an access error, even when that process shares the file for
// deletion as Node.js does: the plugin host reading the token, or another
// program such as an antivirus scanner. A reader holds the file only briefly, so writeToken tries again
// every tokenRenameRetry for up to tokenRenameWait and then gives the
// error, with which run ends before it listens.
func writeToken(path, token string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(token); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	deadline := time.Now().Add(tokenRenameWait)
	for {
		err := os.Rename(tmp.Name(), path)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(tokenRenameRetry)
	}
}

// lockDataDir takes the instance lock of dir, trying again every lockRetry
// while another process holds it. It returns a nil lock and no error when
// ctx has ended, also when the lock was just taken: the caller then reads
// no file of dir and opens no listener.
func lockDataDir(ctx context.Context, dir string) (*store.Lock, error) {
	path := filepath.Join(dir, lockFile)
	waiting := false
	for {
		lock, ok, err := store.TryLock(path)
		if err != nil {
			return nil, err
		}
		if ok {
			if ctx.Err() != nil {
				lock.Release()
				return nil, nil
			}
			if waiting {
				log.Printf("took %s", path)
			}
			return lock, nil
		}
		if !waiting {
			log.Printf("another Lamplighter process holds %s; waiting for it to exit", path)
			waiting = true
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		timer := time.NewTimer(lockRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil
		case <-timer.C:
		}
	}
}

// checkListen refuses an internal listener address whose host is not
// localhost or a loopback IP address. The internal listener takes no key:
// it serves the page, and with it the API token, to any request with a
// loopback Host. Access from elsewhere goes through public_listen and
// admin_key.
func checkListen(addr string) error {
	hostPart, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-listen %q: %w", addr, err)
	}
	if strings.EqualFold(hostPart, "localhost") {
		return nil
	}
	if ip := net.ParseIP(hostPart); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("-listen %q: the internal listener takes no key and must be on a loopback address (127.0.0.1, ::1 or localhost); use public_listen with admin_key for access from elsewhere", addr)
}

// loopback reports whether addr is bound to a loopback address only.
func loopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}
