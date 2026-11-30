package cli

import (
	"flag"
	"fmt"
	"runtime"
	"strings"

	"layerstitch/catalog"
	"layerstitch/oci"
)

type selector struct {
	ref      string
	tag      string
	platform string
}

func (s *selector) flags(f *flag.FlagSet) {
	f.StringVar(&s.ref, "ref", "", "source tag or exact digest")
	f.StringVar(&s.tag, "tag", "", "local binding name")
	f.StringVar(&s.platform, "platform", "linux/"+runtime.GOARCH, "target linux/arch[/variant]")
}

func (s selector) target() (oci.Platform, error) {
	if !oci.SafeName(s.tag) {
		return oci.Platform{}, invalid("-tag must be a valid local name")
	}
	p, err := oci.ParsePlatform(s.platform)
	if err != nil {
		return oci.Platform{}, usageError{err}
	}
	return p, nil
}

func importLayout(a invocation, args []string) error {
	f := a.flags()
	path := f.String("layout", "", "directory holding index.json")
	var choice selector
	choice.flags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	if *path == "" {
		return invalid("-layout is required")
	}
	platform, err := choice.target()
	if err != nil {
		return err
	}
	result, err := a.node.ImportLayout(a.ctx, *path, choice.ref, choice.tag, platform)
	return a.emit(result, err)
}

func pull(a invocation, args []string) error {
	f := a.flags()
	address := f.String("registry", "", "loopback registry base URL")
	repo := f.String("repository", "", "repository name under /v2")
	var choice selector
	choice.flags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	if *address == "" || *repo == "" || choice.ref == "" {
		return invalid("-registry, -repository and -ref are required")
	}
	platform, err := choice.target()
	if err != nil {
		return err
	}
	source, err := oci.OpenRegistry(*address, *repo)
	if err != nil {
		return usageError{err}
	}
	result, err := a.node.Import(a.ctx, source, choice.ref, choice.tag, platform)
	return a.emit(result, err)
}

func exportLayout(a invocation, args []string) error {
	f := a.flags()
	destination := f.String("out", "", "new OCI Layout directory")
	names := f.String("tags", "", "comma-separated local tags (all by default)")
	if err := parse(f, args); err != nil {
		return err
	}
	if *destination == "" {
		return invalid("-out is required")
	}
	var tags []string
	if *names != "" {
		tags = strings.Split(*names, ",")
		for _, tag := range tags {
			if !oci.SafeName(tag) {
				return invalid(fmt.Sprintf("invalid export tag %q", tag))
			}
		}
	}
	result, err := a.node.Export(a.ctx, *destination, tags)
	return a.emit(result, err)
}

func tagFlag(a invocation, args []string) (string, error) {
	f := a.flags()
	value := f.String("tag", "", "local image tag")
	if err := parse(f, args); err != nil {
		return "", err
	}
	if !oci.SafeName(*value) {
		return "", invalid("-tag must be a valid local name")
	}
	return *value, nil
}

func unpack(a invocation, args []string) error {
	f := a.flags()
	tag := f.String("tag", "", "local image tag")
	policy := f.String("policy", "", "materialization policy (default: established root's policy)")
	if err := parse(f, args); err != nil {
		return err
	}
	if !oci.SafeName(*tag) {
		return invalid("-tag must be a valid local name")
	}
	if *policy != "" && !catalog.ValidPolicy(*policy) {
		return invalid("-policy must be linux-copy-v1 or linux-copy-v2")
	}
	result, err := a.node.UnpackPolicy(a.ctx, *tag, *policy)
	return a.emit(result, err)
}

func convert(a invocation, args []string) error {
	f := a.flags()
	tag := f.String("tag", "", "local image tag")
	policy := f.String("policy", "", "target materialization policy")
	if err := parse(f, args); err != nil {
		return err
	}
	if !oci.SafeName(*tag) {
		return invalid("-tag must be a valid local name")
	}
	if !catalog.ValidPolicy(*policy) {
		return invalid("-policy must be linux-copy-v1 or linux-copy-v2")
	}
	result, err := a.node.Convert(a.ctx, *tag, *policy)
	return a.emit(result, err)
}

func verifyImage(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.VerifyImage(a.ctx, tag)
	return a.emit(result, err)
}

func untag(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	removed, err := a.node.Untag(a.ctx, tag)
	return a.emit(struct {
		Tag     string `json:"tag"`
		Removed bool   `json:"removed"`
	}{tag, removed}, err)
}

func status(a invocation, args []string) error {
	if err := parse(a.flags(), args); err != nil {
		return err
	}
	result, err := a.node.Status(a.ctx)
	return a.emit(result, err)
}
