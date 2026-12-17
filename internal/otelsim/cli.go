package otelsim

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

const cliUsage = `Usage: clickcannon otelsim <command> [flags]

Commands that work on an otelsim spec, the file that says what to simulate.
None of them sends anything anywhere; a run is started with
"clickcannon --config <file>" and "otelsim.enabled: true" in that file.

  init       write the default spec: every unit and metric listed, all on
  validate   check a spec against the catalog and plan it
  describe   show a unit of the catalog: its metrics, attributes and events
  plan       show what a spec would generate: units, series, rows per second
  sample     print some of what a spec generates: a unit's metrics and logs,
             or a trace
  upgrade    add what a newer catalog brings to a spec, keeping its choices

Run "clickcannon otelsim <command> -h" for a command's flags.
`

// errUsage marks a mistake in how a command was called; the message has
// already been printed.
var errUsage = errors.New("usage")

// CLI runs "clickcannon otelsim <command>" and returns the process's exit
// code: 0 on success, 1 when the command failed, 2 when it was misused.
func CLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, cliUsage)
		return 2
	}
	var run func([]string, io.Writer, io.Writer) error
	switch args[0] {
	case "init":
		run = cliInit
	case "validate":
		run = cliValidate
	case "describe":
		run = cliDescribe
	case "plan":
		run = cliPlan
	case "sample":
		run = cliSample
	case "upgrade":
		run = cliUpgrade
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, cliUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "clickcannon otelsim: unknown command %q\n\n%s", args[0], cliUsage)
		return 2
	}
	switch err := run(args[1:], stdout, stderr); {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	default:
		fmt.Fprintf(stderr, "clickcannon otelsim %s: %v\n", args[0], err)
		return 1
	}
}

// newFlags makes the flag set of a command. usage is the line after the
// command's name; about says what the command does.
func newFlags(name, usage, about string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: clickcannon otelsim %s %s\n\n%s\n\nFlags:\n", name, usage, about)
		fs.PrintDefaults()
	}
	return fs
}

// parse reads a command's flags, which may come before or after its
// arguments, and returns the arguments.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer, maxArgs int) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, errUsage
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		rest = append(rest, args[0])
		args = args[1:]
	}
	if len(rest) > maxArgs {
		fmt.Fprintf(stderr, "clickcannon otelsim %s: unexpected argument %q\n", fs.Name(), rest[maxArgs])
		fs.Usage()
		return nil, errUsage
	}
	return rest, nil
}

func specArg(rest []string) string {
	if len(rest) > 0 {
		return rest[0]
	}
	return ""
}

func cliInit(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("init", "[flags]", "Writes the default spec: every unit, metric and event of the catalog, listed\nand switched on. Edit it to choose what a run emits.", stderr)
	out := fs.String("o", "otelsim.yaml", `file to write, or "-" for standard output`)
	topology := fs.String("topology", "", "also write the built-in service topology to this file, and have the spec use it")
	force := fs.Bool("force", false, "overwrite existing files")
	catalogDir := fs.String("catalog", "", "catalog directory to use in place of the built-in catalog")
	if _, err := parse(fs, args, stderr, 0); err != nil {
		return err
	}
	cat, err := LoadCatalog(*catalogDir)
	if err != nil {
		return err
	}
	sp := spec.Default(cat)
	if *topology != "" {
		if err := writeNew(*topology, world.DefaultTopologyYAML(), *force); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "wrote %s\n", *topology)
		sp.Topology = *topology
		if *out != "-" && !filepath.IsAbs(*topology) {
			// The spec names its topology relative to itself.
			if rel, err := filepath.Rel(filepath.Dir(*out), *topology); err == nil {
				sp.Topology = filepath.ToSlash(rel)
			}
		}
	}
	data := spec.Render(sp, cat)
	if *out == "-" {
		_, err := stdout.Write(data)
		return err
	}
	if err := writeNew(*out, data, *force); err != nil {
		return err
	}
	rep := sp.Check(cat)
	fmt.Fprintf(stderr, "wrote %s: %d units, %d metrics, %d events\n", *out, rep.TotalUnits, rep.TotalMetrics, rep.TotalEvents)
	return nil
}

// writeNew writes a file, refusing to replace one unless told to.
func writeNew(path string, data []byte, force bool) error {
	if !force {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s exists (use --force to overwrite it)", path)
		}
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}

// modelFlags are the flags of the commands that plan a spec.
type modelFlags struct {
	catalog  *string
	overlays *string
	seed     *string
	now      *string
}

func addModelFlags(fs *flag.FlagSet) *modelFlags {
	return &modelFlags{
		catalog:  fs.String("catalog", "", "catalog directory to use in place of the built-in catalog"),
		overlays: fs.String("overlays", "", "directory of overlays to use on top of the built-in ones, in place of the spec's"),
		seed:     fs.String("seed", "", "seed to use when the spec has none"),
		now:      fs.String("now", "", "plan as if the run started at this time (RFC 3339) instead of now"),
	}
}

func (f *modelFlags) build(specPath string) (*Model, error) {
	o := ModelOptions{CatalogDir: *f.catalog, SpecPath: specPath, Seed: *f.seed, OverlayDir: *f.overlays}
	if *f.now != "" {
		t, err := time.Parse(time.RFC3339, *f.now)
		if err != nil {
			return nil, fmt.Errorf("--now: %w", err)
		}
		o.Now = t
	}
	return BuildModel(o)
}

func cliValidate(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("validate", "[flags] [spec]", "Checks a spec: that it parses, that everything it names exists in the\ncatalog, and that it can be planned. Without a spec, checks the default one.", stderr)
	mf := addModelFlags(fs)
	strict := fs.Bool("strict", false, "fail on warnings too")
	rest, err := parse(fs, args, stderr, 1)
	if err != nil {
		return err
	}
	m, err := mf.build(specArg(rest))
	if err != nil {
		return err
	}
	for _, w := range m.Warnings {
		fmt.Fprintln(stdout, "warning:", w)
	}
	rep := m.Spec.Check(m.Catalog)
	fmt.Fprintf(stdout, "ok: %d of %d units, %d of %d metrics and %d of %d events enabled; %d time series planned\n",
		rep.EnabledUnits, rep.TotalUnits, rep.EnabledMetrics, rep.TotalMetrics, rep.EnabledEvents, rep.TotalEvents, m.Plan.Series)
	if n := len(rep.Unlisted); n > 0 {
		fmt.Fprintf(stdout, "note: the catalog has %d units, metrics or events the spec does not list; they follow its defaults (\"clickcannon otelsim upgrade\" lists them)\n", n)
	}
	if *strict && len(m.Warnings) > 0 {
		return fmt.Errorf("%d warnings", len(m.Warnings))
	}
	return nil
}

func cliPlan(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("plan", "[flags] [spec]", "Shows what a spec would generate: each unit with its instances, metrics and\ntime series, and the rows per second the run writes to each table. Without a\nspec, plans the default one.", stderr)
	mf := addModelFlags(fs)
	silent := fs.Bool("silent", false, "also list the enabled metrics that produce no series, with the reason")
	rest, err := parse(fs, args, stderr, 1)
	if err != nil {
		return err
	}
	m, err := mf.build(specArg(rest))
	if err != nil {
		return err
	}
	printPlan(stdout, m, *silent)
	return nil
}

func printPlan(w io.Writer, m *Model, silent bool) {
	fmt.Fprintf(w, "catalog   %s\n", catalogVersions(m.Catalog))
	fmt.Fprintf(w, "seed      %s\n", m.Seed)
	fmt.Fprintf(w, "window    %s to %s", time.Unix(m.Start, 0).UTC().Format(time.RFC3339), time.Unix(m.End, 0).UTC().Format(time.RFC3339))
	if m.Spec.Time.Live {
		fmt.Fprint(w, ", then live")
	}
	fmt.Fprintf(w, "\nworld     %d nodes, %d services, %d pods, %d infrastructure instances\n\n",
		len(m.World.Nodes), len(m.World.Services), len(m.World.Pods), len(m.World.Instances()))

	fmt.Fprintf(w, "%-22s %-16s %9s %9s %9s %7s  %s\n", "UNIT", "CATEGORY", "INSTANCES", "METRICS", "SERIES", "EVENTS", "MODEL")
	units := append([]string(nil), m.UnitNames()...)
	by := map[string]int{}
	for i, u := range m.Plan.Units {
		by[u.Unit] = i
	}
	silentMetrics := 0
	for _, id := range units {
		u := m.Plan.Units[by[id]]
		model := "heuristic"
		if u.Overlay {
			model = "curated"
		}
		fmt.Fprintf(w, "%-22s %-16s %9d %9s %9d %7d  %s\n", u.Unit, u.Category, u.Instances, fmt.Sprintf("%d/%d", u.Metrics, u.Enabled), u.Series, u.Events, model)
		silentMetrics += len(u.Silent)
		if silent {
			for _, s := range u.Silent {
				fmt.Fprintf(w, "    no series: %s\n", s)
			}
		}
	}

	r := m.Rates()
	fmt.Fprintf(w, "\n%d time series in %d streams; %d log sources; %d application events\n", m.Plan.Series, len(m.Plan.Streams), len(m.Plan.Logs), len(m.Plan.AppEvents))
	if silentMetrics > 0 && !silent {
		fmt.Fprintf(w, "%d enabled metrics produce no series (--silent lists them)\n", silentMetrics)
	}
	fmt.Fprintln(w, "\nrows per second of simulated time, at mean load:")
	total := 0.0
	for _, t := range []sink.Table{sink.Gauge, sink.Sum, sink.Histogram} {
		if r.Points[t] > 0 {
			fmt.Fprintf(w, "  %-18s %10.1f\n", t.String(), r.Points[t])
			total += r.Points[t]
		}
	}
	if m.Traces != nil {
		st := measureTraces(m, 300)
		if m.Spec.Signals.Traces {
			fmt.Fprintf(w, "  %-18s %10.1f   (%.1f requests/s, %.1f spans per trace)\n", "traces", st.spans, r.Requests, st.spansPerTrace)
			total += st.spans
		}
		if m.Spec.Signals.Logs {
			fmt.Fprintf(w, "  %-18s %10.1f   (%.1f from services, %.1f from infrastructure)\n", "logs", st.logs+r.Logs, st.logs, r.Logs)
			total += st.logs + r.Logs
		}
	} else if r.Logs > 0 {
		fmt.Fprintf(w, "  %-18s %10.1f\n", "logs", r.Logs)
		total += r.Logs
	}
	fmt.Fprintf(w, "  %-18s %10.1f\n", "total", total)
	if span := m.End - m.Start; span > 0 {
		fmt.Fprintf(w, "\nthe backfill of %s is about %s rows\n", (time.Duration(span) * time.Second).String(), humanCount(total*float64(span)))
	}
	if len(m.Warnings) > 0 {
		fmt.Fprintln(w)
		for _, wn := range m.Warnings {
			fmt.Fprintln(w, "warning:", wn)
		}
	}
}

func humanCount(v float64) string {
	switch {
	case v >= 1e9:
		return fmt.Sprintf("%.1f billion", v/1e9)
	case v >= 1e6:
		return fmt.Sprintf("%.1f million", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.0f thousand", v/1e3)
	}
	return fmt.Sprintf("%.0f", v)
}

func cliUpgrade(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("upgrade", "[flags] <spec>", "Brings a spec up to date with the catalog: units, metrics and events the spec\ndoes not list yet are added with the value its defaults give them. Nothing the\nspec already says is changed, and comments it carried are replaced by the\nstandard ones.", stderr)
	out := fs.String("o", "", `file to write (default: the spec itself; "-" for standard output)`)
	check := fs.Bool("check", false, "write nothing; fail if the spec is not up to date")
	catalogDir := fs.String("catalog", "", "catalog directory to use in place of the built-in catalog")
	rest, err := parse(fs, args, stderr, 1)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		fs.Usage()
		return errUsage
	}
	path := rest[0]
	cat, err := LoadCatalog(*catalogDir)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if bytes.Contains(old, []byte("${")) {
		// Upgrade writes the whole spec out again, with values where the
		// references were.
		return fmt.Errorf("%s takes values from the environment (${...}), which upgrade would replace with the values themselves: upgrade a copy without them", path)
	}
	sp, err := spec.Parse(old)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	rep := sp.Check(cat)
	sort.Strings(rep.Unlisted)
	sort.Strings(rep.Unknown)
	for _, name := range rep.Unlisted {
		fmt.Fprintln(stderr, "added:", name)
	}
	for _, name := range rep.Unknown {
		fmt.Fprintln(stderr, "not in the catalog (kept):", name)
	}
	sp.Fill(cat)
	data := spec.Render(sp, cat)
	changed := !bytes.Equal(data, old)
	if *check {
		if changed {
			return fmt.Errorf("%s is not up to date with the catalog (%d additions)", path, len(rep.Unlisted))
		}
		fmt.Fprintf(stderr, "%s is up to date\n", path)
		return nil
	}
	target := path
	if *out != "" {
		target = *out
	}
	if target == "-" {
		_, err := stdout.Write(data)
		return err
	}
	if !changed && target == path {
		fmt.Fprintf(stderr, "%s is up to date\n", path)
		return nil
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "wrote %s: %d additions\n", target, len(rep.Unlisted))
	return nil
}

// firstLine shortens a description to its first sentence or line.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 100 {
		s = s[:97] + "..."
	}
	return s
}
