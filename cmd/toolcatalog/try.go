package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// tryWait is how long one tool may take: a Rust tool is compiled.
const tryWait = 20 * time.Minute

// The errors of a tool whose turn did not come. The daily run tries it again the next
// day, like one that failed.
const (
	atLimit = "not tried, because the request limit was reached"
	noTime  = "not tried, because the time was up"
)

// tried is what one tool's installation came to.
type tried struct {
	Name       string `json:"name"`
	Source     string `json:"source"`
	Version    string `json:"version,omitempty"`
	Checksum   string `json:"checksum,omitempty"`
	Provenance string `json:"provenance,omitempty"`
	// Error is why it could not be installed, empty when it could.
	Error   string `json:"error,omitempty"`
	Seconds int    `json:"seconds"`
}

// tryReport is the file `try` writes.
type tryReport struct {
	Catalog string  `json:"catalog"`
	Tools   []tried `json:"tools"`
}

// runTry installs tools of a catalog for real, each into an empty place, and
// writes what came of it. It ends well whatever the tools do: the report says it.
func runTry(args []string) {
	fl := flag.NewFlagSet("try", flag.ContinueOnError)
	catalogPath := fl.String("catalog", "tool-catalog.json", "compiled catalog whose tools to install")
	part := fl.Int("part", 1, "which of -parts parts of the catalog to install, from 1")
	parts := fl.Int("parts", 1, "how many parts the catalog is cut into, by each tool's name")
	also := fl.String("also", "", "comma-separated tools to install too, whichever part they are in")
	limit := fl.Duration("for", 0, "how long to begin new tools, no limit when 0")
	outPath := fl.String("out", "tries.json", "where to write the report")
	parseFlags(fl, args)
	if *parts < 1 || *part < 1 || *part > *parts {
		log.Fatal("toolcatalog try: -part must be between 1 and -parts")
	}
	catalog := readCatalog(*catalogPath)
	path, err := filepath.Abs(*catalogPath)
	if err != nil {
		fatalf("toolcatalog try: %v", err)
	}
	ctx := context.Background()
	cfg := toolbelt.Config{CatalogPath: path, Logger: slog.New(slog.DiscardHandler), KeepVersions: -1}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		if cfg.GitHub, err = tryClient(ctx, token); err != nil {
			fatalf("toolcatalog try: %v", err)
		}
	}
	until := time.Now().Add(cmp.Or(*limit, 1000*time.Hour))
	report := tryAll(catalog, partOf(catalog, *part, *parts, strings.Split(*also, ",")), until, func(name string) (toolbelt.ToolInfo, error) {
		return tryOne(ctx, cfg, name)
	})
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fatalf("toolcatalog try: %v", err)
	}
	if err := os.WriteFile(*outPath, append(data, '\n'), 0o600); err != nil {
		fatalf("toolcatalog try: %v", oserr.Reduce(err))
	}
}

// partOf is the catalog's tools that belong to part, and those of also that it
// has, sorted. A tool stays in its part when others come and go.
func partOf(catalog *toolbelt.Catalog, part, parts int, also []string) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(catalog.Entries)) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(name))
		if h.Sum32()%uint32(parts) == uint32(part-1) || slices.Contains(also, name) { //nolint:gosec // both are small and checked
			names = append(names, name)
		}
	}
	return names
}

// tryClient reads GitHub with token, for its higher request limit.
func tryClient(ctx context.Context, token string) (*forgeapi.Client, error) {
	conn := forgeapi.Connection{WebBaseURL: "https://github.com", Family: forgeapi.FamilyGitHub}
	var err error
	if conn.Credential, err = forgeapi.NewStaticSource(conn, masked.NewSecret(token), forgeapi.WithMutations(false)); err != nil {
		return nil, err
	}
	return forgeapi.Open(ctx, conn, forgeapi.WithMutations(false))
}

// tryAll gives each of names to try, beginning none after until, and reports what came
// of it.
func tryAll(catalog *toolbelt.Catalog, names []string, until time.Time, try func(name string) (toolbelt.ToolInfo, error)) *tryReport {
	report := &tryReport{Catalog: catalog.Generated, Tools: []tried{}}
	stopped := "" // why no further tool is begun
	for i, name := range names {
		got := tried{Name: name, Source: catalog.Entries[name].Source}
		if stopped == "" && time.Now().After(until) {
			stopped = noTime
		}
		if stopped == "" {
			start := time.Now()
			row, err := try(name)
			got.Version, got.Checksum, got.Provenance = row.Version, row.Checksum, row.Provenance
			got.Seconds = int(time.Since(start).Seconds())
			if _, limited := toolbelt.ForgeRateLimitOf(err); limited {
				stopped = atLimit
			} else if err != nil {
				got.Error = strings.ReplaceAll(err.Error(), "toolbelt: ", "")
			} else if row.IncompleteVersion != "" {
				got.Error = row.IncompleteVersion + " has no file for this machine"
			}
		}
		got.Error = cmp.Or(got.Error, stopped)
		fmt.Fprintf(stdout, "%3d of %d  %-30s %-12s %s\n", i+1, len(names), name, got.Version, cmp.Or(got.Error, "ok"))
		report.Tools = append(report.Tools, got)
	}
	return report
}

// tryOne installs name into an empty place, and returns its row and why it could
// not be installed.
func tryOne(ctx context.Context, cfg toolbelt.Config, name string) (row toolbelt.ToolInfo, err error) {
	dir, err := os.MkdirTemp("", "toolcatalog-try-*")
	if err != nil {
		return row, oserr.Reduce(err)
	}
	defer os.RemoveAll(dir)
	cfg.ConfigDir, cfg.ToolsDir = dir, filepath.Join(dir, "tools")
	engine, err := toolbelt.New(&cfg)
	if err != nil {
		return row, err
	}
	// It also ends an installation that took too long.
	defer func() { _ = engine.Shutdown(ctx) }()
	err = install(ctx, engine, name)
	if inv, ierr := engine.Inventory(); ierr == nil {
		if i := slices.IndexFunc(inv.Tools, func(t toolbelt.ToolInfo) bool { return t.Name == name }); i >= 0 {
			row = inv.Tools[i]
		}
	}
	return row, err
}

func install(ctx context.Context, e *toolbelt.Engine, name string) error {
	ctx, cancel := context.WithTimeout(ctx, tryWait)
	defer cancel()
	job, err := e.Add(ctx, &toolbelt.AddRequest{Name: name})
	if err != nil {
		return err
	}
	done, err := e.Wait(ctx, job.ID)
	switch {
	case err != nil:
		return err
	case done.State == toolbelt.JobDone:
		return nil
	case done.Err() != nil:
		return done.Err()
	}
	return errors.New(cmp.Or(done.Error, done.State))
}
