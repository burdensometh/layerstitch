package cli

import (
	"flag"
	"fmt"
	"runtime"
	"strings"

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

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	if value == "" {
		return fmt.Errorf("empty value")
	}
	*s = append(*s, value)
	return nil
}

type importFlags struct {
	selector
	mirrors stringList
}

func (i *importFlags) flags(f *flag.FlagSet, mirrorHelp string) {
	i.selector.flags(f)
	f.Var(&i.mirrors, "mirror", mirrorHelp)
}

func importLayout(a invocation, args []string) error {
	f := a.flags()
	path := f.String("layout", "", "directory holding index.json")
	var choice importFlags
	choice.flags(f, "additional OCI Layout for digest-addressed objects (repeatable, tried in order)")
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
	paths := append([]string{*path}, choice.mirrors...)
	result, err := a.node.ImportLayouts(a.ctx, paths, choice.ref, choice.tag, platform)
	return a.emit(result, err)
}

func pull(a invocation, args []string) error {
	f := a.flags()
	address := f.String("registry", "", "loopback registry base URL")
	repo := f.String("repository", "", "repository name under /v2")
	var choice importFlags
	choice.flags(f, "additional loopback registry URL (repeatable, tried in order for missing objects)")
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
	sources := []oci.Source{source}
	for _, mirror := range choice.mirrors {
		mirrorSource, err := oci.OpenRegistry(mirror, *repo)
		if err != nil {
			return usageError{fmt.Errorf("mirror %s: %w", mirror, err)}
		}
		sources = append(sources, mirrorSource)
	}
	result, err := a.node.ImportSources(a.ctx, sources, choice.ref, choice.tag, platform)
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
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.Unpack(a.ctx, tag)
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
