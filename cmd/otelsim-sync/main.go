// otelsim-sync regenerates otelsim's catalog from the upstream OpenTelemetry
// definitions: the semantic-conventions registries and the collector-contrib
// receivers' metadata.
//
// Run it from the repository root:
//
//	go run ./cmd/otelsim-sync                 # newest upstream releases
//	go run ./cmd/otelsim-sync --pinned        # re-generate from the versions in lock.yaml
//	go run ./cmd/otelsim-sync --check         # exit 1 if upstream has moved on
//	go run ./cmd/otelsim-sync --semconv v1.46.0 --contrib v0.167.0 --genai v0.1.0
//
// It writes the catalog data files, prints a report of what changed, and
// regenerates the default spec (otelsim.default.yaml) so every unit and metric
// stays listed there.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/specsync"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "otelsim-sync:", err)
		os.Exit(2)
	}
}

func run() error {
	var (
		semconv  = flag.String("semconv", "latest", "semantic-conventions release tag, or \"latest\"")
		genai    = flag.String("genai", "latest", "semantic-conventions-genai release tag, or \"latest\"")
		contrib  = flag.String("contrib", "latest", "opentelemetry-collector-contrib release tag, or \"latest\"")
		pinned   = flag.Bool("pinned", false, "use the versions already recorded in lock.yaml")
		noGenAI  = flag.Bool("no-genai", false, "leave the GenAI registry out")
		out      = flag.String("out", filepath.FromSlash("internal/otelsim/catalog/data"), "catalog data directory to write")
		check    = flag.Bool("check", false, "write nothing; exit 1 if the catalog would change")
		report   = flag.String("report", "", "also write the change report (Markdown) to this file")
		specOut  = flag.String("spec-out", "otelsim.default.yaml", "default spec file to regenerate (\"\" to skip)")
		semFile  = flag.String("semconv-file", "", "offline: path to a resolved registry-dev.yaml (requires --semconv)")
		genFile  = flag.String("genai-file", "", "offline: path to a resolved GenAI registry-dev.yaml (requires --genai)")
		contribD = flag.String("contrib-dir", "", "offline: directory holding receiver/**/metadata.yaml (requires --contrib)")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	old, err := catalog.LoadGroupsDir(*out)
	if err != nil {
		return fmt.Errorf("reading the existing catalog in %s: %w", *out, err)
	}

	opts := specsync.Options{
		SemconvVersion: *semconv,
		GenAIVersion:   *genai,
		ContribVersion: *contrib,
		SemconvFile:    *semFile,
		GenAIFile:      *genFile,
		ContribDir:     *contribD,
		SkipGenAI:      *noGenAI,
		Token:          os.Getenv("GITHUB_TOKEN"),
		Logf:           func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) },
	}
	if *pinned {
		for name, dst := range map[string]*string{
			"semconv":           &opts.SemconvVersion,
			"genai":             &opts.GenAIVersion,
			"collector-contrib": &opts.ContribVersion,
		} {
			if v := old.Lock.Version(name); v != "" {
				*dst = v
			} else if name != "genai" || !*noGenAI {
				return fmt.Errorf("--pinned: lock.yaml has no version for %s", name)
			}
		}
	}

	in, err := specsync.Fetch(ctx, opts)
	if err != nil {
		return err
	}
	cur, err := specsync.Build(in)
	if err != nil {
		return err
	}

	// Build units to validate the unit map against the new groups, and to
	// report patterns that no longer match anything.
	um, err := catalog.ReadUnitMap(*out)
	if err != nil {
		return err
	}
	if err := cur.BuildUnits(um); err != nil {
		return err
	}

	rep := specsync.Diff(old, cur)
	rep.Unmatched = cur.UnmatchedPatterns(um)
	md := rep.Markdown()
	fmt.Print(md)
	if *report != "" {
		if err := os.WriteFile(*report, []byte(md), 0o644); err != nil {
			return err
		}
	}

	if *check {
		if !rep.Empty() {
			fmt.Fprintln(os.Stderr, "otelsim-sync: the catalog is out of date with upstream (run without --check to update)")
			os.Exit(1)
		}
		return nil
	}

	if err := cur.WriteDir(*out); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %d groups to %s\n", len(cur.Groups), *out)

	if *specOut != "" {
		if err := writeDefaultSpec(cur, *specOut); err != nil {
			return fmt.Errorf("regenerating %s: %w", *specOut, err)
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", *specOut)
	}
	return nil
}
