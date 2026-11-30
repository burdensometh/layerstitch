package reclaim

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/roots"
	"layerstitch/views"
)

type Issue struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Detail string `json:"detail"`
}

type Count struct {
	Live         int `json:"live"`
	Unreferenced int `json:"unreferenced"`
	Shared       int `json:"shared"`
}

type Audit struct {
	Generation     uint64  `json:"generation"`
	Deep           bool    `json:"deep"`
	Healthy        bool    `json:"healthy"`
	AsOfNS         int64   `json:"asOfNS"`
	Blobs          Count   `json:"blobs"`
	Roots          Count   `json:"roots"`
	ActiveViews    int     `json:"activeViews"`
	ExpiredViews   int     `json:"expiredViews"`
	Interrupted    int     `json:"interrupted"`
	Retired        int     `json:"retired"`
	ContentStaging int     `json:"contentStaging"`
	RootStaging    int     `json:"rootStaging"`
	Promotions     int     `json:"promotions"`
	Issues         []Issue `json:"issues"`
}

type ownership struct {
	blobs      map[oci.Digest]oci.Descriptor
	blobOwners map[oci.Digest]int
	rootOwners map[oci.Digest]int
}

func (a *Audit) issue(kind, id string, err error) {
	a.Healthy = false
	a.Issues = append(a.Issues, Issue{Kind: kind, ID: id, Detail: err.Error()})
}

func (m Manager) Audit(ctx context.Context, deep bool) (Audit, error) {
	report := Audit{Deep: deep, Healthy: true, Issues: []Issue{}}
	err := m.Catalog.View(ctx, func(tx *catalog.Tx) error {
		now := m.now()
		state := tx.State
		report.AsOfNS, report.Generation = now.UnixNano(), state.Generation
		report.Interrupted, report.Retired = len(state.Prepared), len(state.Retired)
		report.Promotions = len(state.Promotions)
		owned := owners(state, now, &report)
		if err := m.auditObjects(ctx, owned, &report); err != nil {
			return err
		}
		if err := m.auditRoots(ctx, state, owned, &report); err != nil {
			return err
		}
		evidence, err := m.Objects.Staging()
		if err != nil {
			return err
		}
		report.ContentStaging = len(evidence)
		working, err := m.Roots.Staging()
		report.RootStaging = len(working)
		return err
	})
	if err != nil {
		report.Healthy = false
	}
	return report, err
}

func owners(state catalog.State, now time.Time, report *Audit) ownership {
	result := ownership{
		blobs: map[oci.Digest]oci.Descriptor{}, blobOwners: map[oci.Digest]int{}, rootOwners: map[oci.Digest]int{},
	}
	for _, tag := range state.Tags() {
		_, image, _ := state.Image(tag)
		seen := map[oci.Digest]bool{}
		for _, desc := range image.Closure() {
			if previous, ok := result.blobs[desc.Digest]; ok && previous.Size != desc.Size {
				report.issue("descriptor", string(desc.Digest), fmt.Errorf("size differs across tags"))
			}
			result.blobs[desc.Digest] = desc
			if !seen[desc.Digest] {
				result.blobOwners[desc.Digest]++
			}
			seen[desc.Digest] = true
		}
		chain := oci.Digest("")
		if len(image.Diffs) == 0 && state.Snapshots[oci.EmptyChain].Chain != "" {
			result.rootOwners[oci.EmptyChain]++
		}
		for _, diff := range image.Diffs {
			chain = oci.Extend(chain, diff)
			if state.Snapshots[chain].Chain != "" {
				result.rootOwners[chain]++
			}
		}
	}
	for _, tag := range state.PendingTags() {
		_, image, err := state.Promotion(tag)
		if err != nil {
			report.issue("promotion", tag, err)
			continue
		}
		seen := map[oci.Digest]bool{}
		for _, desc := range image.Closure() {
			result.blobs[desc.Digest] = desc
			if !seen[desc.Digest] {
				result.blobOwners[desc.Digest]++
			}
			seen[desc.Digest] = true
		}
		chain := oci.Digest("")
		if len(image.Diffs) == 0 && state.Snapshots[oci.EmptyChain].Chain != "" {
			result.rootOwners[oci.EmptyChain]++
		}
		for _, diff := range image.Diffs {
			chain = oci.Extend(chain, diff)
			if state.Snapshots[chain].Chain != "" {
				result.rootOwners[chain]++
			}
		}
	}
	for _, name := range sortedKeys(state.Pins) {
		result.addAncestry(state, state.Pins[name])
	}
	for _, token := range sortedKeys(state.Views) {
		lease := state.Views[token]
		if !lease.Active(now) {
			report.ExpiredViews++
			continue
		}
		report.ActiveViews++
		snapshot, ok := state.Snapshots[lease.Chain]
		if !ok || !views.Matches(lease, snapshot) {
			report.issue("view", token, fmt.Errorf("active token is not bound to an existing snapshot generation"))
			continue
		}
		result.addAncestry(state, lease.Chain)
	}
	return result
}

func (o ownership) addAncestry(state catalog.State, chain oci.Digest) {
	for count := 0; chain != "" && count < oci.MaxLayers; count++ {
		o.rootOwners[chain]++
		chain = state.Snapshots[chain].Parent
	}
}

func (c *Count) current(owners int) {
	if owners == 0 {
		c.Unreferenced++
		return
	}
	c.Live++
	if owners > 1 {
		c.Shared++
	}
}

func (m Manager) auditObjects(ctx context.Context, o ownership, a *Audit) error {
	objects, err := m.Objects.List(ctx)
	if err != nil {
		return err
	}
	seen := map[oci.Digest]bool{}
	for _, file := range objects {
		a.Blobs.current(o.blobOwners[file.Digest])
		seen[file.Digest] = true
		desc, known := o.blobs[file.Digest]
		if !known {
			desc = oci.Descriptor{MediaType: "application/octet-stream", Digest: file.Digest, Size: file.Bytes}
		} else if desc.Size != file.Bytes {
			a.issue("blob", string(file.Digest), fmt.Errorf("size %d expected %d", file.Bytes, desc.Size))
			continue
		}
		if a.Deep {
			if err := m.Objects.Copy(ctx, desc, io.Discard); err != nil {
				a.issue("blob", string(file.Digest), err)
			}
		}
	}
	for _, id := range sortedKeys(o.blobs) {
		if !seen[id] {
			a.issue("blob", string(id), fmt.Errorf("missing referenced descriptor"))
		}
	}
	return ctx.Err()
}

func (m Manager) auditRoots(ctx context.Context, state catalog.State, o ownership, a *Audit) error {
	physical, err := m.Roots.List(ctx)
	if err != nil {
		return err
	}
	byToken := map[string]catalog.Snapshot{}
	for _, snapshot := range state.Snapshots {
		byToken[snapshot.Token] = snapshot
	}
	found := map[string]bool{}
	for _, root := range physical {
		snapshot, registered := byToken[root.Token]
		found[root.Token] = true
		a.Roots.current(o.rootOwners[snapshot.Chain])
		if registered {
			path, _, err := m.Roots.Read(snapshot)
			if err == nil && a.Deep {
				err = verifyTree(ctx, path, snapshot.Inventory)
			}
			if err != nil {
				a.issue("root", root.Token, err)
			}
		}
	}
	tokens := make([]string, 0, len(byToken))
	for token := range byToken {
		tokens = append(tokens, token)
	}
	sort.Strings(tokens)
	for _, token := range tokens {
		if !found[token] {
			a.issue("root", token, fmt.Errorf("ready root directory is missing"))
		}
	}
	return ctx.Err()
}

func verifyTree(ctx context.Context, path string, expected oci.Digest) error {
	inventory, err := roots.Scan(ctx, path)
	if err != nil {
		return err
	}
	actual, err := inventory.Digest()
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("inventory mismatch expected %s got %s", expected, actual)
	}
	return nil
}
