// Package cli connects product commands to the same persistent node API.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"layerstitch/internal/node"
)

const usage = `Usage: layerstitch [-store DIR] [-config FILE] COMMAND [FLAGS]

import       Load a selected image from a local OCI Layout
pull         Load a selected image from a loopback Distribution v2 registry
stage        Import an image as a pending promotion without moving the tag
stage-pull   Stage an image resolved from a loopback Distribution registry
unpack-stage Build the root of a staged image while the tag serves the old root
stage-status Report a staged candidate and whether its ChainID is openable
promote      Atomically switch a tag to its fully ready staged root
abort        Discard a staged promotion without changing the live tag
export       Export one or more selected tags as an OCI Layout
unpack       Apply the verified image layers and publish root snapshots
status       Show catalog, store, and lease state
verify-image Verify the complete stored OCI descriptor closure
verify-layout Verify all reachable OCI objects in an exported or source layout
chain        Show the ordered physical and logical layer bindings
recover      Verify and adopt a fully published interrupted root
audit        Reconcile catalog references, OCI objects, and physical snapshot state
diff         Compare recorded trees, metadata, and link groups of two snapshots
inspect      Print a snapshot inventory and optionally verify the actual tree
view-open    Acquire a lease and make a root directory available for mounting
view-get     Read the details of an active lease
view-close   Release a view by token
untag        Remove a local image reference
pin          Keep a committed snapshot
unpin        Remove a snapshot pin
prune        Preview or apply snapshot and OCI object reclamation

COMMAND -h prints per-command flags.
`

type config struct {
	Version int         `json:"version"`
	Store   string      `json:"store"`
	Limits  node.Limits `json:"limits"`
}

type invocation struct {
	ctx  context.Context
	node *node.Node
	out  io.Writer
	name string
}

type command func(invocation, []string) error

var commands = map[string]command{
	"import": importLayout, "pull": pull, "export": exportLayout, "unpack": unpack,
	"stage": stage, "stage-pull": stagePull, "unpack-stage": unpackStage, "promote": promote,
	"stage-status": stageStatus, "abort": abort,
	"status": status, "inspect": inspect, "verify-image": verifyImage, "verify-layout": verifyLayout,
	"recover": recovery, "chain": chain,
	"audit": audit, "diff": diff,
	"view-open": openView, "view-get": getView, "view-close": closeView,
	"untag": untag, "pin": pin, "unpin": unpin, "prune": prune,
}

type usageError struct{ error }

func invalid(message string) error { return usageError{fmt.Errorf("%s", message)} }

func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	global := flag.NewFlagSet("layerstitch", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.Usage = func() { fmt.Fprint(stdout, usage) }
	store := global.String("store", "", "node store directory")
	configFile := global.String("config", "", "JSON configuration")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, err)
		return 2
	}
	if global.NArg() == 0 {
		global.Usage()
		return 2
	}
	name := global.Arg(0)
	run, valid := commands[name]
	if !valid {
		fmt.Fprintf(stderr, "unknown command %q\n", name)
		return 2
	}
	app := invocation{ctx: ctx, out: stdout, name: name}
	commandArgs := global.Args()[1:]
	if len(commandArgs) > 0 && (commandArgs[0] == "-h" || commandArgs[0] == "--help") {
		_ = run(app, commandArgs)
		return 0
	}
	if name == "verify-layout" {
		return finish(name, run(app, commandArgs), stderr)
	}
	cfg, err := loadConfig(*configFile, *store)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	app.node, err = node.Open(cfg.Store, cfg.Limits)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return finish(name, run(app, commandArgs), stderr)
}

func finish(name string, err error, stderr io.Writer) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	fmt.Fprintf(stderr, "%s: %v\n", name, err)
	var invalid usageError
	if errors.As(err, &invalid) {
		return 2
	}
	return 1
}

func loadConfig(path, store string) (config, error) {
	cfg := config{Version: 1, Store: ".layerstitch"}
	if path != "" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return config{}, err
		}
		f, err := os.Open(abs)
		if err != nil {
			return config{}, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, (128<<10)+1))
		if err != nil {
			return config{}, err
		}
		if len(data) > 128<<10 {
			return config{}, fmt.Errorf("configuration too large")
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&cfg); err != nil {
			return config{}, err
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return config{}, fmt.Errorf("unexpected content after configuration")
		}
		if cfg.Store != "" && !filepath.IsAbs(cfg.Store) {
			cfg.Store = filepath.Join(filepath.Dir(abs), cfg.Store)
		}
	}
	if store != "" {
		cfg.Store = store
	}
	if cfg.Version != 1 || strings.TrimSpace(cfg.Store) == "" {
		return config{}, fmt.Errorf("expected a v1 configuration with a store")
	}
	return cfg, nil
}

func (a invocation) flags() *flag.FlagSet {
	f := flag.NewFlagSet(a.name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Usage = func() {
		fmt.Fprintf(a.out, "Usage: layerstitch %s [FLAGS]\n", a.name)
		f.SetOutput(a.out)
		f.PrintDefaults()
		f.SetOutput(io.Discard)
	}
	return f
}

func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if f.NArg() != 0 {
		return invalid("unexpected positional argument " + f.Arg(0))
	}
	return nil
}

func (a invocation) emit(result any, operation error) error {
	encoder := json.NewEncoder(a.out)
	encoder.SetEscapeHTML(false)
	return errors.Join(operation, encoder.Encode(result))
}
