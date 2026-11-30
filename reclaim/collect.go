// Package reclaim marks the two independent OCI and snapshot reference graphs.
package reclaim

import (
	"context"
	"fmt"
	"sort"
	"time"

	"layerstitch/catalog"
	"layerstitch/content"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

type Manager struct {
	Catalog      catalog.Repository
	Objects      content.Store
	Roots        roots.Store
	Now          func() time.Time
	BeforeDelete func(context.Context, Deletion) error
	AfterRetire  func(context.Context, catalog.Snapshot) error
	AfterDelete  func(context.Context, Deletion) error
}

type Policy struct {
	DryRun bool
	Grace  time.Duration
}

type Deletion struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Bytes  int64  `json:"bytes,omitempty"`
}

type Report struct {
	Generation      uint64     `json:"generation"`
	DryRun          bool       `json:"dryRun"`
	LiveRoots       int        `json:"liveRoots"`
	LiveBlobs       int        `json:"liveBlobs"`
	ReferenceVisits int        `json:"referenceVisits"`
	Planned         []Deletion `json:"planned"`
	Applied         []Deletion `json:"applied"`
	RemovedBytes    int64      `json:"removedBytes"`
}

type plan struct {
	entries []Deletion
	roots   map[catalog.RootKey]bool
	blobs   map[oci.Digest]bool
	images  map[oci.Digest]bool
	visits  int
}

func newPlan() *plan {
	return &plan{entries: []Deletion{}, roots: map[catalog.RootKey]bool{}, blobs: map[oci.Digest]bool{}, images: map[oci.Digest]bool{}}
}

func (m Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m Manager) Collect(ctx context.Context, policy Policy) (Report, error) {
	result := Report{DryRun: policy.DryRun, Planned: []Deletion{}, Applied: []Deletion{}}
	if policy.Grace < 0 {
		return result, fmt.Errorf("negative collection grace")
	}
	run := m.Catalog.Update
	if policy.DryRun {
		run = m.Catalog.View
	}
	err := run(ctx, func(tx *catalog.Tx) error {
		result.Generation = tx.State.Generation
		now := m.now()
		p, err := m.mark(ctx, tx.State, now, policy.Grace)
		if err != nil {
			return err
		}
		result.LiveRoots, result.LiveBlobs, result.ReferenceVisits = len(p.roots), len(p.blobs), p.visits
		result.Planned = p.entries
		if policy.DryRun {
			return nil
		}
		return m.sweep(ctx, tx, p.entries, &result)
	})
	return result, err
}

func (p *plan) add(kind, id, why string, bytes int64) {
	p.entries = append(p.entries, Deletion{Kind: kind, ID: id, Reason: why, Bytes: bytes})
}

// ancestry marks one exact policy's parent chain. Every variant of an ancestor
// chain is independent, so a tag under one policy never retains the other.
func (p *plan) ancestry(state catalog.State, policy string, chain oci.Digest) error {
	count := 0
	for chain != "" {
		count++
		p.visits++
		if count > oci.MaxLayers {
			return fmt.Errorf("%w: ancestry exceeds layer maximum", oci.ErrInvalid)
		}
		root, ok := state.Root(policy, chain)
		if !ok {
			return fmt.Errorf("%w: missing root ancestor %s/%s", oci.ErrInvalid, policy, chain)
		}
		p.roots[catalog.Key(policy, chain)] = true
		chain = root.Parent
	}
	return nil
}

func (p *plan) markImage(state catalog.State, image oci.Image) error {
	p.images[image.Manifest.Digest] = true
	for _, desc := range image.Closure() {
		p.visits++
		p.blobs[desc.Digest] = true
	}
	if len(image.Diffs) == 0 {
		// An empty image keeps every ready variant of its reserved chain.
		for key := range state.Snapshots {
			if key.Chain() != oci.EmptyChain {
				continue
			}
			if err := p.ancestry(state, key.Policy(), oci.EmptyChain); err != nil {
				return err
			}
		}
		return nil
	}
	var prefix oci.Digest
	for _, diff := range image.Diffs {
		prefix = oci.Extend(prefix, diff)
		p.visits++
		// Both policy variants of a ready prefix are retained while the tag lives.
		for key := range state.Snapshots {
			if key.Chain() != prefix {
				continue
			}
			if err := p.ancestry(state, key.Policy(), prefix); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m Manager) mark(ctx context.Context, state catalog.State, now time.Time, grace time.Duration) (*plan, error) {
	p := newPlan()
	for _, tag := range state.Tags() {
		_, image, _ := state.Image(tag)
		if err := p.markImage(state, image); err != nil {
			return nil, err
		}
	}
	for _, name := range sortedKeys(state.Pins) {
		pin := state.Pins[name]
		if err := p.ancestry(state, catalog.NormalizePolicy(pin.Policy), pin.Chain); err != nil {
			return nil, err
		}
	}
	for _, token := range sortedKeys(state.Views) {
		lease := state.Views[token]
		if !lease.Active(now) {
			p.add("view", token, "expired", 0)
			continue
		}
		if root, ok := state.Root(lease.Policy, lease.Chain); !ok || !views.Matches(lease, root) {
			return nil, fmt.Errorf("%w: active view %s has no matching root", oci.ErrInvalid, token)
		}
		if err := p.ancestry(state, catalog.NormalizePolicy(lease.Policy), lease.Chain); err != nil {
			return nil, err
		}
	}
	for _, token := range sortedKeys(state.Prepared) {
		p.add("prepared", token, "interrupted-unpack", 0)
	}
	for _, key := range sortedKeys(state.Images) {
		if !p.images[key] {
			p.add("image", string(key), "no-tag", 0)
		}
	}
	if err := m.rootCandidates(ctx, state, p, now, grace); err != nil {
		return nil, err
	}
	if err := m.blobCandidates(ctx, p, now, grace); err != nil {
		return nil, err
	}
	return p, nil
}

func (m Manager) rootCandidates(ctx context.Context, state catalog.State, p *plan, now time.Time, grace time.Duration) error {
	actual, err := m.Roots.List(ctx)
	if err != nil {
		return err
	}
	tokenMap := map[string]roots.Object{}
	for _, object := range actual {
		tokenMap[object.Token] = object
	}
	// Ready grace roots also retain their ancestors while still visible.
	for key, root := range state.Snapshots {
		item, found := tokenMap[root.Token]
		if found && grace > 0 && item.Modified.After(now.Add(-grace)) {
			if err := p.ancestry(state, key.Policy(), key.Chain()); err != nil {
				return err
			}
		}
	}
	tokens := map[string]bool{}
	for key, root := range state.Snapshots {
		tokens[root.Token] = true
		if p.roots[key] {
			if _, exists := tokenMap[root.Token]; !exists {
				return fmt.Errorf("%w: live root %s has missing directory", oci.ErrInvalid, key)
			}
		}
	}
	ready := orderedRetirements(state, p.roots)
	for _, key := range ready {
		p.add("snapshot", string(key), "unreachable", 0)
	}
	for _, token := range sortedKeys(state.Retired) {
		tokens[token] = true
		p.add("retired", token, "incomplete-deletion", 0)
	}
	for _, object := range actual {
		if !tokens[object.Token] && (grace == 0 || !object.Modified.After(now.Add(-grace))) {
			p.add("orphan-root", object.Token, "no-ready-generation", 0)
		}
	}
	staged, err := m.Roots.Staging()
	if err != nil {
		return err
	}
	for _, name := range staged {
		p.add("unpack-stage", name, "interrupted-unpack", 0)
	}
	return nil
}

func orderedRetirements(state catalog.State, marked map[catalog.RootKey]bool) []catalog.RootKey {
	depths := map[catalog.RootKey]int{}
	var depth func(key catalog.RootKey) int
	depth = func(key catalog.RootKey) int {
		chain := key.Chain()
		if chain == "" {
			return 0
		}
		if value, ok := depths[key]; ok {
			return value
		}
		parent, ok := state.Snapshots[key]
		next := catalog.RootKey("")
		if ok && parent.Parent != "" {
			next = catalog.Key(key.Policy(), parent.Parent)
		}
		value := 1 + depth(next)
		depths[key] = value
		return value
	}
	result := []catalog.RootKey{}
	for _, key := range sortedRootKeys(state.Snapshots) {
		if !marked[key] {
			result = append(result, key)
			depth(key)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return depths[result[i]] > depths[result[j]] })
	return result
}

func sortedRootKeys[V any](items map[catalog.RootKey]V) []catalog.RootKey {
	keys := make([]catalog.RootKey, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

func (m Manager) blobCandidates(ctx context.Context, p *plan, now time.Time, grace time.Duration) error {
	blobs, err := m.Objects.List(ctx)
	if err != nil {
		return err
	}
	for _, blob := range blobs {
		if !p.blobs[blob.Digest] && (grace == 0 || !blob.Modified.After(now.Add(-grace))) {
			p.add("blob", string(blob.Digest), "unreachable", blob.Bytes)
		}
	}
	staged, err := m.Objects.Staging()
	if err != nil {
		return err
	}
	for _, name := range staged {
		p.add("content-stage", name, "interrupted-import", 0)
	}
	return nil
}

func sortedKeys[K ~string, V any](items map[K]V) []K {
	keys := make([]K, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}
