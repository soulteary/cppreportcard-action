package app

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/soulteary/cppreportcard-action/internal/checker"
	"github.com/soulteary/cppreportcard-action/internal/config"
	"github.com/soulteary/cppreportcard-action/internal/model"
	"github.com/soulteary/cppreportcard-action/internal/project"
	"github.com/soulteary/cppreportcard-action/internal/report"
)

// Run returns 0 for success, 1 for a policy violation, 2 for incomplete analysis or invalid input.
func Run(args []string, stdout, stderr io.Writer, version string) int {
	opts, e := parseOptions(args, stderr)
	if e != nil {
		if e == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if opts.ver {
		fmt.Fprintln(stdout, version)
		return 0
	}
	fail := func(e error) int { fmt.Fprintln(stderr, e); return 2 }
	if e = opts.validate(); e != nil {
		return fail(e)
	}
	abs, e := projectRoot(opts.root)
	if e != nil {
		return fail(e)
	}
	c, e := opts.loadConfig(abs)
	if e != nil {
		return fail(e)
	}
	files, e := project.Discover(abs, c.Exclude)
	if e != nil {
		return fail(e)
	}
	if len(files) == 0 {
		return fail(fmt.Errorf("no C/C++ files found"))
	}
	r := model.Result{SchemaVersion: 1, ScoringVersion: 1, Mode: c.Mode, Files: len(files), Checks: []model.Check{}}
	configData, _ := json.Marshal(c)
	r.Profile = fmt.Sprintf("%x", sha256.Sum256(configData))
	units := loadUnits(abs, c, files, &r)
	prior, e := baselineFingerprints(resolvePath(abs, opts.baseline), r)
	if e != nil {
		return fail(e)
	}
	runChecks(abs, c, files, units, &r)
	report.Finalize(&r, prior)
	outputDir := resolvePath(abs, opts.output)
	if e = report.Write(outputDir, r); e != nil {
		return fail(e)
	}
	if e = printResult(stdout, r, outputDir, opts.asJSON); e != nil {
		return fail(e)
	}
	return policyExit(r, opts.policy, opts.threshold)
}

type cliOptions struct {
	root       string
	cfg        string
	mode       string
	db         string
	output     string
	baseline   string
	policy     string
	threshold  float64
	asJSON     bool
	ver        bool
	positional bool
}

func parseOptions(args []string, stderr io.Writer) (cliOptions, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("cppreportcard-cli", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.root, "directory", ".", "project root")
	fs.StringVar(&opts.cfg, "config", "", "JSON configuration path relative to project root")
	fs.StringVar(&opts.mode, "mode", "", "basic or full (overrides config)")
	fs.StringVar(&opts.db, "compile-commands", "", "compilation database path relative to project root")
	fs.StringVar(&opts.output, "output-dir", ".cppreportcard", "report directory relative to project root")
	fs.StringVar(&opts.baseline, "baseline", "", "previous report.json (same mode and scoring version)")
	fs.StringVar(&opts.policy, "fail-on", "new-errors", "none, errors, new-errors, or findings")
	fs.Float64Var(&opts.threshold, "threshold", 0, "minimum score 0..100; 0 disables")
	fs.BoolVar(&opts.asJSON, "json", false, "emit result JSON to stdout; exit policy still applies")
	fs.BoolVar(&opts.ver, "version", false, "print version")
	e := fs.Parse(args)
	opts.positional = fs.NArg() != 0
	return opts, e
}

func (opts cliOptions) validate() error {
	if opts.positional {
		return fmt.Errorf("unexpected positional arguments")
	}
	if math.IsNaN(opts.threshold) || math.IsInf(opts.threshold, 0) || opts.threshold < 0 || opts.threshold > 100 {
		return fmt.Errorf("threshold must be 0..100")
	}
	switch opts.policy {
	case "none", "errors", "new-errors", "findings":
	default:
		return fmt.Errorf("invalid fail-on policy")
	}
	return nil
}

func projectRoot(root string) (string, error) {
	abs, e := filepath.Abs(root)
	if e != nil {
		return "", e
	}
	return filepath.EvalSymlinks(abs)
}

func resolvePath(root, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func (opts cliOptions) loadConfig(abs string) (config.Config, error) {
	c, e := config.Load(resolvePath(abs, opts.cfg))
	if e != nil {
		return config.Config{}, e
	}
	if opts.mode != "" {
		c.Mode = opts.mode
	}
	if c.Mode != "basic" && c.Mode != "full" {
		return config.Config{}, fmt.Errorf("invalid mode")
	}
	if opts.db != "" {
		c.CompileCommands = opts.db
	}
	return c, nil
}

func loadUnits(abs string, c config.Config, files []string, r *model.Result) []project.Command {
	var units []project.Command
	var e error
	if c.Mode == "full" {
		units, e = project.LoadCommands(abs, c.CompileCommands, c.Exclude)
		if e != nil {
			r.Checks = append(r.Checks, model.Check{Tool: "compilation-database", Status: "error", Error: e.Error(), Diagnostics: []model.Diagnostic{}})
		}
	}
	if c.Mode == "full" && len(units) > 0 {
		covered := map[string]bool{}
		for _, unit := range units {
			rel, _ := project.Relative(abs, unit.File)
			covered[rel] = true
		}
		for _, file := range files {
			switch strings.ToLower(filepath.Ext(file)) {
			case ".c", ".cc", ".cpp", ".cxx":
				if !covered[file] {
					r.Checks = append(r.Checks, model.Check{Tool: "compilation-coverage", Status: "error", Error: "source missing from compilation database: " + file, Diagnostics: []model.Diagnostic{}})
				}
			}
		}
	}
	return units
}

func runChecks(abs string, c config.Config, files []string, units []project.Command, r *model.Result) {
	runner := checker.Runner{Root: abs, Config: c}
	r.Checks = append(r.Checks, runner.Format(files))
	if c.Mode == "full" && len(units) == 0 {
		r.Checks = append(r.Checks, model.Check{Tool: "clang-tidy", Status: "skipped", Error: "invalid compilation database", Diagnostics: []model.Diagnostic{}}, model.Check{Tool: "cppcheck", Status: "skipped", Error: "invalid compilation database", Diagnostics: []model.Diagnostic{}})
	} else {
		r.Checks = append(r.Checks, runner.Cppcheck(files, units))
		if c.Mode == "full" {
			r.Checks = append(r.Checks, runner.Tidy(units))
		} else {
			r.Checks = append(r.Checks, model.Check{Tool: "clang-tidy", Status: "skipped", Error: "requires full mode", Diagnostics: []model.Diagnostic{}})
		}
	}
}

func baselineFingerprints(path string, r model.Result) (map[string]bool, error) {
	prior := map[string]bool{}
	if path != "" {
		data, e := os.ReadFile(path)
		if e != nil {
			return nil, e
		}
		var old model.Result
		if e = json.Unmarshal(data, &old); e != nil {
			return nil, e
		}
		if old.SchemaVersion != 1 || old.ScoringVersion != 1 || old.Mode != r.Mode || old.Profile != r.Profile || !old.Complete {
			return nil, fmt.Errorf("baseline must be complete and match schema, scoring version, mode and analysis configuration")
		}
		for _, check := range old.Checks {
			for _, d := range check.Diagnostics {
				prior[d.Fingerprint] = true
			}
		}
	}
	return prior, nil
}

func printResult(stdout io.Writer, r model.Result, outputDir string, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if e := enc.Encode(r); e != nil {
			return e
		}
	} else {
		fmt.Fprintf(stdout, "C++ Report Card: %s (%s, %s)\nReports: %s\n", r.Grade, r.Mode, r.Status, outputDir)
	}
	return nil
}

func policyExit(r model.Result, policy string, threshold float64) int {
	if !r.Complete {
		return 2
	}
	violated := threshold > 0 && r.Score != nil && *r.Score < threshold
	for _, check := range r.Checks {
		for _, d := range check.Diagnostics {
			if policy == "findings" || (policy == "errors" && d.Severity == "error") || (policy == "new-errors" && d.Severity == "error" && d.New) {
				violated = true
			}
		}
	}
	if violated {
		return 1
	}
	return 0
}
