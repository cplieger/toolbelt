package main

import (
	"cmp"
	"context"
	"encoding/json"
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
	"github.com/cplieger/go/masked"
	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// tryWait is how long one tool may take: a Rust tool is compiled.
const tryWait = 20 * time.Minute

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
	// Untried names the tools left out because GitHub's request limit was reached.
	Untried []string `json:"untried,omitempty"`
}

// runTry installs tools of a catalog for real, each into an empty place, and
// writes what came of it. It ends well whatever the tools do: the report says it.
func runTry(args []string) {
	fl := flag.NewFlagSet("try", flag.ContinueOnError)
	catalogPath := fl.String("catalog", "tool-catalog.json", "compiled catalog whose tools to install")
	part := fl.Int("part", 1, "which of -parts parts of the catalog to install, from 1")
	parts := fl.Int("parts", 1, "how many parts the catalog is cut into, by each tool's name")
	also := fl.String("also", "", "comma-separated tools to install too, whichever part they are in")
	outPath := fl.String("out", "tries.json", "where to write the report")
	parseFlags(fl, args)
	if *parts < 1 || *part < 1 || *part > *parts {
		log.Fatal("toolcatalog try: -part must be between 1 and -parts")
	}
	catalog := readCatalog(*catalogPath)
	names := partOf(catalog, *part, *parts, strings.Split(*also, ","))
	dir, err := os.MkdirTemp("", "toolcatalog-try-*")
	if err != nil {
		fatalf("toolcatalog try: %v", oserr.Reduce(err))
	}
	ctx := context.Background()
	engine, err := tryEngine(ctx, dir, *catalogPath, os.Getenv("GITHUB_TOKEN"))
	if err != nil {
		fatalf("toolcatalog try: %v", err)
	}
	report := tryAll(ctx, engine, catalog, names)
	_ = engine.Shutdown(ctx)
	_ = os.RemoveAll(dir)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fatalf("toolcatalog try: %v", err)
	}
	if err := os.WriteFile(*outPath, append(data, '\n'), 0o644); err != nil {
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

// tryEngine is an engine over an empty folder, whose GitHub requests carry token
// when there is one.
func tryEngine(ctx context.Context, dir, catalogPath, token string) (*toolbelt.Engine, error) {
	catalogPath, err := filepath.Abs(catalogPath)
	if err != nil {
		return nil, err
	}
	cfg := &toolbelt.Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), CatalogPath: catalogPath,
		Logger: slog.New(slog.DiscardHandler), KeepVersions: -1,
	}
	if token != "" {
		conn := forgeapi.Connection{WebBaseURL: "https://github.com", Family: forgeapi.FamilyGitHub}
		if conn.Credential, err = forgeapi.NewStaticSource(conn, masked.NewSecret(token), forgeapi.WithMutations(false)); err != nil {
			return nil, err
		}
		client, err := forgeapi.Open(ctx, conn, forgeapi.WithMutations(false))
		if err != nil {
			return nil, err
		}
		cfg.GitHub = client
	}
	return toolbelt.New(cfg)
}

// trier is what tryAll needs of an engine.
type trier interface {
	Add(ctx context.Context, req *toolbelt.AddRequest) (*toolbelt.Job, error)
	Wait(ctx context.Context, id string) (*toolbelt.Job, error)
	Remove(name string) (*toolbelt.Job, []string, error)
	Inventory() (*toolbelt.Inventory, error)
}

func tryAll(ctx context.Context, e trier, catalog *toolbelt.Catalog, names []string) *tryReport {
	report := &tryReport{Catalog: catalog.Generated, Tools: []tried{}}
	for i, name := range names {
		start := time.Now()
		err := tryOne(ctx, e, name)
		if limit, ok := toolbelt.ForgeRateLimitOf(err); ok {
			fmt.Fprintf(stdout, "GitHub's request limit is reached at %s (%s). %d tools are left for the next run\n", name, limit.Family, len(names)-i)
			report.Untried = names[i:]
			return report
		}
		got := tried{Name: name, Source: catalog.Entries[name].Source, Seconds: int(time.Since(start).Seconds())}
		if err != nil {
			got.Error = strings.ReplaceAll(err.Error(), "toolbelt: ", "")
		}
		if row := rowOf(e, name); row != nil {
			got.Version, got.Checksum, got.Provenance = row.Version, row.Checksum, row.Provenance
		}
		fmt.Fprintf(stdout, "%3d of %d  %-30s %-12s %s\n", i+1, len(names), name, got.Version, cmp.Or(got.Error, "ok"))
		report.Tools = append(report.Tools, got)
		// What it needed stays for the next one: node, uv, Go.
		if job, _, err := e.Remove(name); err == nil && job != nil {
			_, _ = e.Wait(ctx, job.ID)
		}
	}
	return report
}

// tryOne installs name and returns why it could not.
func tryOne(ctx context.Context, e trier, name string) error {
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
	return fmt.Errorf("%s", cmp.Or(done.Error, done.State))
}

func rowOf(e trier, name string) *toolbelt.ToolInfo {
	inv, err := e.Inventory()
	if err != nil {
		return nil
	}
	for i := range inv.Tools {
		if inv.Tools[i].Name == name {
			return &inv.Tools[i]
		}
	}
	return nil
}
