package cli

import (
	"flag"
	"time"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

type reference struct {
	tag   string
	chain string
}

func (r *reference) flags(f *flag.FlagSet) {
	f.StringVar(&r.tag, "tag", "", "select current local image tag")
	f.StringVar(&r.chain, "chain", "", "select exact ChainID")
}

func (r reference) target() (views.Target, error) {
	if (r.tag == "") == (r.chain == "") {
		return views.Target{}, invalid("set one of -tag or -chain")
	}
	if r.tag != "" && !oci.SafeName(r.tag) || r.chain != "" && !oci.Digest(r.chain).Valid() {
		return views.Target{}, invalid("invalid tag or chain")
	}
	return views.Target{Tag: r.tag, Chain: oci.Digest(r.chain)}, nil
}

func inspect(a invocation, args []string) error {
	f := a.flags()
	var ref reference
	ref.flags(f)
	deep := f.Bool("deep", false, "scan actual filesystem and verify recorded inventory")
	if err := parse(f, args); err != nil {
		return err
	}
	target, err := ref.target()
	if err != nil {
		return err
	}
	result, err := a.node.Inspect(a.ctx, target, *deep)
	return a.emit(result, err)
}

func openView(a invocation, args []string) error {
	f := a.flags()
	var ref reference
	ref.flags(f)
	ttl := f.Duration("ttl", views.DefaultTTL, "initial lease duration")
	if err := parse(f, args); err != nil {
		return err
	}
	target, err := ref.target()
	if err != nil {
		return err
	}
	result, err := a.node.ViewService().Open(a.ctx, target, *ttl)
	return a.emit(result, err)
}

func getView(a invocation, args []string) error {
	f := a.flags()
	token := f.String("token", "", "active view token")
	if err := parse(f, args); err != nil {
		return err
	}
	if !catalog.ValidToken(*token) {
		return invalid("invalid -token")
	}
	result, err := a.node.ViewService().Get(a.ctx, *token)
	return a.emit(result, err)
}

func closeView(a invocation, args []string) error {
	f := a.flags()
	token := f.String("token", "", "view token")
	term := f.Uint64("term", 0, "fence to a specific lease term; requires -fence to take effect")
	fenced := f.Bool("fence", false, "enable term fencing (a legacy v1 hold is term 0)")
	if err := parse(f, args); err != nil {
		return err
	}
	if !catalog.ValidToken(*token) {
		return invalid("valid -token is required")
	}
	req := views.CloseRequest{Token: *token}
	if *fenced {
		req.IfTerm = term
	}
	released, err := a.node.ViewService().Close(a.ctx, req)
	return a.emit(struct {
		Token    string `json:"token"`
		Fenced   bool   `json:"fenced"`
		Released bool   `json:"released"`
	}{*token, *fenced, released}, err)
}

func renewView(a invocation, args []string) error {
	f := a.flags()
	token := f.String("token", "", "active view token")
	ttl := f.Duration("ttl", views.DefaultTTL, "renewed lease duration")
	key := f.String("key", "", "idempotency key for this renewal attempt")
	term := f.Uint64("term", 0, "current lease term; legacy v1 holds start at term 0")
	if err := parse(f, args); err != nil {
		return err
	}
	if !catalog.ValidToken(*token) {
		return invalid("valid -token is required")
	}
	if *key == "" {
		return invalid("a non-empty -key is required so retries do not extend twice")
	}
	result, err := a.node.ViewService().Renew(a.ctx, views.RenewRequest{
		Token: *token, TTL: *ttl, Key: *key, IfTerm: *term,
	})
	return a.emit(result, err)
}

func pin(a invocation, args []string) error {
	f := a.flags()
	name := f.String("name", "", "durable root pin")
	var ref reference
	ref.flags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	if !oci.SafeName(*name) {
		return invalid("invalid -name")
	}
	target, err := ref.target()
	if err != nil {
		return err
	}
	err = a.node.Pin(a.ctx, *name, target)
	return a.emit(struct {
		Pinned bool `json:"pinned"`
	}{err == nil}, err)
}

func unpin(a invocation, args []string) error {
	f := a.flags()
	name := f.String("name", "", "durable root pin")
	if err := parse(f, args); err != nil {
		return err
	}
	if !oci.SafeName(*name) {
		return invalid("invalid -name")
	}
	released, err := a.node.Unpin(a.ctx, *name)
	return a.emit(struct {
		Released bool `json:"released"`
	}{released}, err)
}

func prune(a invocation, args []string) error {
	f := a.flags()
	dry := f.Bool("dry-run", false, "report planned deletion without mutating files")
	grace := f.Duration("grace", time.Duration(0), "grace period for unreferenced blobs and roots")
	if err := parse(f, args); err != nil {
		return err
	}
	if *grace < 0 {
		return invalid("negative -grace")
	}
	result, err := a.node.Collector().Collect(a.ctx, reclaim.Policy{DryRun: *dry, Grace: *grace})
	return a.emit(result, err)
}
