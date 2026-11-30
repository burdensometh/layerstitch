package cli

import (
	"layerstitch/oci"
)

// stage imports an image into a pending promotion slot: the tag itself keeps
// serving its current root until an explicit promote.
func stage(a invocation, args []string) error {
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
	result, err := a.node.StageLayout(a.ctx, *path, choice.ref, choice.tag, platform)
	return a.emit(result, err)
}

// stage-pull is the registry counterpart of stage.
func stagePull(a invocation, args []string) error {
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
	result, err := a.node.Stage(a.ctx, source, choice.ref, choice.tag, platform)
	return a.emit(result, err)
}

// unpackStage materializes the root of a tag's staged candidate without
// changing the live binding.
func unpackStage(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.UnpackStaged(a.ctx, tag)
	return a.emit(result, err)
}

// promote performs the ready-only atomic tag switch and reports the generation
// and ChainID that actually went live.
func promote(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.Promote(a.ctx, tag)
	return a.emit(result, err)
}

// abort discards a staged promotion without touching the live tag.
func abort(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	removed, err := a.node.Abort(a.ctx, tag)
	return a.emit(struct {
		Tag     string `json:"tag"`
		Aborted bool   `json:"aborted"`
	}{tag, removed}, err)
}

// stageStatus reports the staged candidate and whether its chain is openable.
func stageStatus(a invocation, args []string) error {
	tag, err := tagFlag(a, args)
	if err != nil {
		return err
	}
	result, err := a.node.PromotionStatus(a.ctx, tag)
	return a.emit(result, err)
}
