package cli

import (
	"flag"
	"fmt"

	"layerstitch/oci"
)

func verifyLayout(a invocation, args []string) error {
	f := a.flags()
	source := f.String("layout", "", "OCI Layout to check independently")
	if err := parse(f, args); err != nil {
		return err
	}
	if *source == "" {
		return invalid("-layout is required")
	}
	result, err := oci.VerifyLayout(a.ctx, *source)
	return a.emit(result, err)
}

func recovery(a invocation, args []string) error {
	f := a.flags()
	dry := f.Bool("dry-run", false, "inspect prepared attempts without changing the catalog")
	if err := parse(f, args); err != nil {
		return err
	}
	result, err := a.node.Recover(a.ctx, *dry)
	return a.emit(result, err)
}

func chain(a invocation, args []string) error {
	f := a.flags()
	tag := f.String("tag", "", "local image tag (required)")
	deep := f.Bool("deep", false, "verify stored layer bytes and recorded ancestral inventories")
	if err := parse(f, args); err != nil {
		return err
	}
	if !oci.SafeName(*tag) {
		return invalid("-tag must be a valid local name")
	}
	result, err := a.node.Chain(a.ctx, *tag, *deep)
	return a.emit(result, err)
}

func links(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.Links(a.ctx, tag)
	return a.emit(result, err)
}

func audit(a invocation, args []string) error {
	f := a.flags()
	deep := f.Bool("deep", false, "hash stored OCI bytes and physical snapshot files")
	if err := parse(f, args); err != nil {
		return err
	}
	result, err := a.node.Collector().Audit(a.ctx, *deep)
	if err == nil && !result.Healthy {
		err = fmt.Errorf("%d integrity issue(s)", len(result.Issues))
	}
	return a.emit(result, err)
}

func diff(a invocation, args []string) error {
	flags := a.flags()
	var before, after reference
	add := func(f *flag.FlagSet, prefix string, r *reference) {
		f.StringVar(&r.tag, prefix+"-tag", "", "select "+prefix+" by image tag")
		f.StringVar(&r.chain, prefix+"-chain", "", "select "+prefix+" by chain digest")
	}
	add(flags, "from", &before)
	add(flags, "to", &after)
	if err := parse(flags, args); err != nil {
		return err
	}
	from, err := before.target()
	if err != nil {
		return invalid("select from by tag or chain")
	}
	to, err := after.target()
	if err != nil {
		return invalid("select to by tag or chain")
	}
	result, err := a.node.Compare(a.ctx, from, to)
	return a.emit(result, err)
}
