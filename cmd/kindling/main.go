// Command kindling sets up and configures self-hosted LLM routers.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/siromivel/kindling/internal/backend"
	"github.com/siromivel/kindling/internal/litellm"
	"github.com/siromivel/kindling/internal/mlflow"
	"github.com/siromivel/kindling/internal/spec"
	"github.com/siromivel/kindling/routers"
	litellmrouter "github.com/siromivel/kindling/routers/litellm"
	mlflowrouter "github.com/siromivel/kindling/routers/mlflow"
)

const usage = `kindling sets up and configures self-hosted LLM routers.

Usage:
  kindling init      write docker-compose.yaml, .env and a starter kindling.yaml
  kindling validate  check kindling.yaml
  kindling plan      show what apply would change on the router
  kindling apply     make the router match kindling.yaml
  kindling serve     run the middleware proxy in front of the router

Run "kindling <command> -h" for a command's flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "init":
		err = runInit(args)
	case "validate":
		err = runValidate(args)
	case "plan":
		err = runPlan(ctx, args, false)
	case "apply":
		err = runPlan(ctx, args, true)
	case "serve":
		err = runServe(ctx, args)
	case "healthcheck":
		// For the edge container's healthcheck, which has no shell or curl.
		err = runHealthcheck(ctx, args)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "kindling: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if errors.Is(err, errChanges) {
		os.Exit(2)
	}
	if err != nil {
		if !errors.Is(err, errReported) {
			fmt.Fprintln(os.Stderr, "kindling:", err)
		}
		os.Exit(1)
	}
}

// errReported means the problem was already printed.
var errReported = errors.New("reported")

// errChanges is `plan -detailed-exitcode` reporting that the router doesn't
// match kindling.yaml. It exits 2, like terraform plan -detailed-exitcode.
var errChanges = errors.New("changes pending")

// parseFlags behaves like flag.ExitOnError but exits 1 on bad flags, not 2, so
// they can't be mistaken for errChanges.
func parseFlags(fs *flag.FlagSet, args []string) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(1)
	}
}

type specFlags struct {
	file, envFile string
}

func (f *specFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.file, "f", "kindling.yaml", "path to kindling.yaml")
	fs.StringVar(&f.envFile, "env-file", "", "path to .env (default: .env next to kindling.yaml)")
}

func (f *specFlags) envPath() string {
	if f.envFile != "" {
		return f.envFile
	}
	return filepath.Join(filepath.Dir(f.file), ".env")
}

// load reads and validates the spec, printing any problems. It fails if there
// are errors; warnings are printed and ignored.
func (f *specFlags) load() (*spec.Spec, spec.Env, backend.Backend, error) {
	env, err := spec.ReadDotenv(f.envPath())
	if err != nil {
		return nil, nil, nil, err
	}
	s, err := spec.Load(f.file, env)
	if err != nil {
		return nil, env, nil, err
	}
	problems := s.Validate()
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, p)
	}
	if spec.HasErrors(problems) {
		return nil, env, nil, errReported
	}
	b, err := newBackend(s, env)
	return s, env, b, err
}

// router is a supported router.type.
type router struct {
	files      *routers.Files
	newBackend func(*spec.Spec, spec.Env) backend.Backend
}

var supportedRouters = map[string]router{
	"litellm": {litellmrouter.Files, func(s *spec.Spec, env spec.Env) backend.Backend { return litellm.New(s, env) }},
	"mlflow":  {mlflowrouter.Files, func(s *spec.Spec, _ spec.Env) backend.Backend { return mlflow.New(s) }},
}

func routerFor(typ string) (router, error) {
	r, ok := supportedRouters[typ]
	if !ok {
		return r, fmt.Errorf("router.type %q is not supported (supported: %s)", typ, routerTypes())
	}
	return r, nil
}

func routerTypes() string {
	return strings.Join(slices.Sorted(maps.Keys(supportedRouters)), ", ")
}

func newBackend(s *spec.Spec, env spec.Env) (backend.Backend, error) {
	r, err := routerFor(s.Router.Type)
	if err != nil {
		return nil, err
	}
	return r.newBackend(s, env), nil
}

// unmetEnv returns the router container settings that the current env lacks.
func unmetEnv(b backend.Backend, s *spec.Spec, env spec.Env) []backend.EnvRequirement {
	var unmet []backend.EnvRequirement
	for _, req := range b.RequiredEnv(s) {
		have, _ := env.Lookup(req.Key)
		if !containsAll(have, req.Value) {
			unmet = append(unmet, req)
		}
	}
	return unmet
}

// containsAll reports whether every comma-separated item of want is in have.
func containsAll(have, want string) bool {
	items := map[string]bool{}
	for v := range strings.SplitSeq(have, ",") {
		items[strings.ToLower(strings.TrimSpace(v))] = true
	}
	for v := range strings.SplitSeq(want, ",") {
		if !items[strings.ToLower(strings.TrimSpace(v))] {
			return false
		}
	}
	return true
}

func warnUnmet(unmet []backend.EnvRequirement, envPath string) {
	for _, req := range unmet {
		fmt.Fprintf(os.Stderr, "warning: %s must be %s (%s); `kindling apply` will set it in %s\n", req.Key, req.Value, req.Reason, envPath)
	}
}

func runValidate(args []string) error {
	var f specFlags
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	f.register(fs)
	explain := fs.Bool("explain", false, "print the effective middleware chain for every endpoint, or only the endpoint named after the flags")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: kindling validate [-f kindling.yaml] [-explain [endpoint]]")
		fs.PrintDefaults()
	}
	parseFlags(fs, args)

	s, env, b, err := f.load()
	if err != nil {
		return err
	}
	if *explain {
		return s.Explain(os.Stdout, fs.Arg(0))
	}
	warnUnmet(unmetEnv(b, s, env), f.envPath())
	summary := fmt.Sprintf("%d connections, %d models, %d endpoints", len(s.Connections), len(s.Models), len(s.Endpoints))
	if s.Middleware != nil {
		summary += fmt.Sprintf(", %d middleware stages", len(s.Middleware.Stages))
	}
	fmt.Printf("%s is valid: %s\n", f.file, summary)
	return nil
}

func runPlan(ctx context.Context, args []string, apply bool) error {
	var f specFlags
	var opts backend.Options
	name := map[bool]string{false: "plan", true: "apply"}[apply]
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	f.register(fs)
	fs.BoolVar(&opts.Prune, "prune", false, "delete kindling-created objects that are no longer in kindling.yaml")
	fs.BoolVar(&opts.RotateSecrets, "rotate-secrets", false, "re-send every API key, even ones that look unchanged")
	var detailedExit bool
	if !apply {
		fs.BoolVar(&detailedExit, "detailed-exitcode", false, "exit 0 if the router matches kindling.yaml, 2 if there are changes, 1 on errors")
	}
	parseFlags(fs, args)

	s, env, b, err := f.load()
	if err != nil {
		return err
	}

	if unmet := unmetEnv(b, s, env); len(unmet) > 0 {
		if !apply {
			warnUnmet(unmet, f.envPath())
		} else {
			for _, req := range unmet {
				if err := spec.SetDotenv(f.envPath(), req.Key, req.Value); err != nil {
					return err
				}
				fmt.Printf("set %s=%s in %s (%s)\n", req.Key, req.Value, f.envPath(), req.Reason)
			}
			fmt.Println("\nRestart the router so it picks these up, then run `kindling apply` again:\n  docker compose up -d --wait")
			return errReported
		}
	}

	plan, err := b.Plan(ctx, s, opts)
	if err != nil {
		return fmt.Errorf("reading router state from %s: %w", s.Router.URL, err)
	}
	printPlan(os.Stdout, s, plan, opts)
	if len(plan.Changes) == 0 {
		return nil
	}
	if !apply {
		if detailedExit {
			return errChanges
		}
		return nil
	}

	fmt.Println()
	err = plan.Apply(ctx, func(c backend.Change) {
		fmt.Printf("%sing %s %s\n", strings.TrimSuffix(string(c.Action), "e"), c.Kind, c.Name)
	})
	if err != nil {
		return err
	}
	fmt.Printf("\nDone. %s\n", b.ApplyNote(s))
	return nil
}

func printPlan(w io.Writer, s *spec.Spec, plan *backend.Plan, opts backend.Options) {
	fmt.Fprintf(w, "%s router at %s\n\n", s.Router.Type, s.Router.URL)
	if len(plan.Changes) == 0 {
		fmt.Fprintln(w, "  no changes; the router matches kindling.yaml")
	}
	for _, c := range plan.Changes {
		fmt.Fprintln(w, " ", c)
	}
	if len(plan.Unmanaged) > 0 {
		fmt.Fprintf(w, "\nNo longer in kindling.yaml (run with -prune to delete):\n  %s\n", strings.Join(plan.Unmanaged, "\n  "))
	}
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	dir := fs.String("dir", ".", "directory to write into")
	routerType := fs.String("router", "", "router to set up: "+routerTypes()+" (default: the existing kindling.yaml's router.type, or mlflow)")
	force := fs.Bool("force", false, "overwrite docker-compose.yaml and kindling.yaml (never .env)")
	composeOnly := fs.Bool("compose", false, "only rewrite docker-compose.yaml, to match kindling.yaml's middleware section")
	parseFlags(fs, args)

	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	specPath, envPath := filepath.Join(*dir, "kindling.yaml"), filepath.Join(*dir, ".env")
	// Everything written has to be for one router, so a kindling.yaml that
	// will be kept decides which.
	typ, replace := *routerType, *force && !*composeOnly
	existing, err := readSpec(specPath, envPath)
	switch {
	case err != nil:
		if !replace && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case existing.Router.Type == "":
		// The kindling.yaml doesn't pick a router yet, so -router (or the
		// default) does.
	case typ == "":
		typ = existing.Router.Type
	case typ != existing.Router.Type && !replace:
		return fmt.Errorf("%s already has router.type %s; use another -dir to set up %s", specPath, existing.Router.Type, typ)
	}
	if typ == "" {
		typ = "mlflow"
	}
	rt, err := routerFor(typ)
	if err != nil {
		return err
	}
	if err := checkKeptEnv(envPath, typ, rt); err != nil {
		return err
	}
	env, err := initialEnv(rt)
	if err != nil {
		return err
	}
	write := func(name string, data []byte, perm os.FileMode, overwrite bool) error {
		path := filepath.Join(*dir, name)
		if _, err := os.Stat(path); err == nil && !overwrite {
			fmt.Printf("kept     %s (already exists)\n", path)
			return nil
		}
		if err := os.WriteFile(path, data, perm); err != nil {
			return err
		}
		fmt.Printf("wrote    %s\n", path)
		return nil
	}

	if !*composeOnly {
		if err := write("kindling.yaml", rt.files.Starter, 0o644, *force); err != nil {
			return err
		}
		if err := write(".env", []byte(env), 0o600, false); err != nil {
			return err
		}
	}
	// The compose file follows whatever kindling.yaml is there now.
	s, err := readSpec(specPath, envPath)
	if err != nil {
		return err
	}
	opts := routers.ComposeOptions{Edge: s.Middleware != nil, PII: s.Middleware.HasStage(spec.StagePII)}
	if err := write("docker-compose.yaml", rt.files.Compose(opts), 0o644, *force || *composeOnly); err != nil {
		return err
	}
	if *composeOnly {
		return nil
	}

	fmt.Print(`
Next:
  1. Edit kindling.yaml (and add API keys to .env if you use hosted models)
  2. docker compose up -d --wait
  3. kindling apply
`)
	return nil
}

// readSpec reads the kindling.yaml at path without its credentials.
func readSpec(path, envPath string) (*spec.Spec, error) {
	env, err := spec.ReadDotenv(envPath)
	if err != nil {
		return nil, err
	}
	s, err := spec.LoadForEdge(path, env)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return s, nil
}

// checkKeptEnv refuses to set up a router next to an .env made for another
// one. init never changes an existing .env, and each router's .env has its
// own secrets, image pins and database name, so the stack wouldn't start.
//
// This is a deliberate choice, not a gap: the alternative is for init to add
// the new router's settings to the kept .env. That means deciding what to do
// with the old router's settings, with values both routers use but set
// differently (POSTGRES_DB, POSTGRES_USER), and with the old Postgres volume,
// which holds the other router's database and password. Revisit it if
// switching a directory between routers turns out to be a real need.
func checkKeptEnv(envPath, typ string, rt router) error {
	if _, err := os.Stat(envPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// Only the file counts: a value exported in one shell is gone when the
	// stack restarts from another.
	kept, err := spec.ReadDotenv(envPath)
	if err != nil {
		return err
	}
	var missing []string
	for _, s := range rt.files.Secrets {
		if kept[s.Key] == "" {
			missing = append(missing, s.Key)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s has no %s, which %s needs, so it was likely made for another router; "+
		"kindling init never changes .env, so use another -dir, or move .env aside and copy your API keys into the new one",
		envPath, strings.Join(missing, ", "), typ)
}

// initialEnv fills the router's env.example with fresh secrets and the
// settings its starter kindling.yaml needs.
func initialEnv(rt router) (string, error) {
	env := string(rt.files.EnvExample)
	for _, s := range rt.files.Secrets {
		env = spec.SetDotenvValue(env, s.Key, s.Prefix+randomHex(32))
	}

	starter, err := spec.Parse(rt.files.Starter, spec.Env{})
	if err != nil {
		return "", fmt.Errorf("starter kindling.yaml: %w", err)
	}
	for _, req := range rt.newBackend(starter, spec.Env{}).RequiredEnv(starter) {
		env = spec.SetDotenvValue(env, req.Key, req.Value)
	}
	return env, nil
}

// randomHex needs no error path: since Go 1.24, crypto/rand.Read never fails.
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
