// Command testserver serves a real engine on an empty folder for the tests of the
// TypeScript client. It prints "LISTEN <url>" and serves until SIGINT or SIGTERM:
// httpapi under /tools, and the engine's callbacks as one JSON value a line under /news.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/httpapi"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "testserver:", err)
		os.Exit(1)
	}
}

// catalog holds one tool, which cannot be installed.
const catalog = `{"entries": {}, "unavailable": {"zzgreet": {"name": "zzgreet", "source": "", "reason": "vfox:example/zzgreet"}}}`

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dir, err := os.MkdirTemp("", "toolbelt-testserver-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	list := filepath.Join(dir, "catalog.json")
	err = os.WriteFile(list, []byte(catalog), 0o600)
	if err != nil {
		return err
	}
	var out news
	e, err := toolbelt.New(&toolbelt.Config{
		CatalogPath:  list,
		ConfigDir:    dir,
		ToolsDir:     filepath.Join(dir, "tools"),
		Logger:       slog.New(slog.DiscardHandler),
		OnJobChanged: func(job *toolbelt.Job) { out.send(map[string]any{"kind": "job", "job": job}) },
		OnJobOutput: func(id string, lines []string) {
			out.send(map[string]any{"kind": "output", "id": id, "lines": lines})
		},
	})
	if err != nil {
		return err
	}
	// Where apt cannot install, the first search waits for the whole package list on
	// disk, which can take a busy machine longer than a test waits for an answer.
	if _, err = e.SearchWithCounts("zzgreet"); err != nil {
		return err
	}
	mux := http.NewServeMux()
	h := httpapi.Handler(e, "/tools")
	mux.Handle("/tools", h)
	mux.Handle("/tools/", h)
	mux.Handle("GET /news", &out)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	fmt.Fprintf(os.Stdout, "LISTEN http://%s\n", ln.Addr())
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, srv.Close(), e.Shutdown(end))
}

// news passes the engine's callbacks on to every reader of /news.
type news struct {
	readers map[chan []byte]struct{}
	mu      sync.Mutex
}

func (n *news) send(v any) {
	line, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for r := range n.readers {
		r <- append(line, '\n')
	}
}

func (n *news) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	lines := make(chan []byte, 1000)
	n.mu.Lock()
	if n.readers == nil {
		n.readers = map[chan []byte]struct{}{}
	}
	n.readers[lines] = struct{}{}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.readers, lines)
		n.mu.Unlock()
	}()
	rc := http.NewResponseController(w)
	for line := []byte("{\"kind\":\"connected\"}\n"); ; {
		if _, err := w.Write(line); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case line = <-lines:
		case <-r.Context().Done():
			return
		}
	}
}
