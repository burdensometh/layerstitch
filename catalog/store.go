package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

const maxCatalogBytes = 64 << 20

type Repository struct {
	Directory    string
	BeforeCommit func(context.Context, State) error
}

type Tx struct {
	State      State
	repository Repository
	ctx        context.Context
	writable   bool
}

func Open(dir string) (Repository, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Repository{}, err
	}
	if err := fsx.EnsureDirectory(dir, 0700); err != nil {
		return Repository{}, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return Repository{}, err
	}
	return Repository{Directory: dir}, nil
}

func (r Repository) View(ctx context.Context, call func(*Tx) error) error {
	return r.run(ctx, false, call)
}

func (r Repository) Update(ctx context.Context, call func(*Tx) error) error {
	return r.run(ctx, true, call)
}

func (r Repository) run(ctx context.Context, write bool, call func(*Tx) error) error {
	lock, err := fsx.Lock(ctx, filepath.Join(r.Directory, "catalog.lock"), write)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := r.read()
	if err != nil {
		return err
	}
	tx := &Tx{State: state, repository: r, ctx: ctx, writable: write}
	defer func() { tx.writable = false }()
	return call(tx)
}

func (r Repository) read() (State, error) {
	f, err := os.Open(filepath.Join(r.Directory, "catalog.v1.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return State{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCatalogBytes+1))
	if err != nil {
		return State{}, err
	}
	if len(data) > maxCatalogBytes {
		return State{}, fmt.Errorf("catalog size exceeded")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var state State
	if err := decoder.Decode(&state); err != nil {
		return State{}, fmt.Errorf("decode catalog: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return State{}, fmt.Errorf("extra bytes in catalog")
	}
	if state.Promotions == nil {
		state.Promotions = map[string]PendingPromotion{}
	}
	return state, state.Validate()
}

func (tx *Tx) Commit() error {
	if !tx.writable {
		return fmt.Errorf("operation requires a live write transaction")
	}
	if err := tx.ctx.Err(); err != nil {
		return err
	}
	if tx.State.Generation == ^uint64(0) {
		return fmt.Errorf("catalog generation exhausted")
	}
	tx.State.Generation++
	if err := tx.State.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(tx.State)
	if err != nil {
		return err
	}
	if len(data) > maxCatalogBytes {
		return fmt.Errorf("catalog size exceeded")
	}
	if tx.repository.BeforeCommit != nil {
		if err := tx.repository.BeforeCommit(tx.ctx, tx.State); err != nil {
			return err
		}
	}
	if err := tx.ctx.Err(); err != nil {
		return err
	}
	return fsx.Atomic(filepath.Join(tx.repository.Directory, "catalog.v1.json"), data, 0600)
}

func Token(prefix string) (string, error) {
	if prefix != "view" && prefix != "root" {
		return "", fmt.Errorf("invalid token prefix")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(id[:]), nil
}

func (tx *Tx) Bind(tag string, image oci.Image) (RefBinding, error) {
	if !oci.SafeName(tag) {
		return RefBinding{}, fmt.Errorf("invalid image tag %q", tag)
	}
	if err := image.Validate(); err != nil {
		return RefBinding{}, err
	}
	key := image.Manifest.Digest
	if prior, ok := tx.State.Refs[tag]; ok && prior.Manifest == key {
		return prior, nil
	}
	delete(tx.State.Promotions, tag)
	tx.State.Images[key] = image
	ref := RefBinding{Tag: tag, Generation: tx.State.Generation + 1, Manifest: key}
	tx.State.Refs[tag] = ref
	return ref, tx.Commit()
}

func (tx *Tx) Forget(tag string) (bool, error) {
	if _, ok := tx.State.Refs[tag]; !ok {
		return false, nil
	}
	delete(tx.State.Refs, tag)
	delete(tx.State.Promotions, tag)
	return true, tx.Commit()
}

// Stage records a verified replacement image for a tag without changing the
// tag's current binding. The observed binding generation is captured so a
// later Promote can reject concurrent publications. Restaging a tag replaces
// its previous candidate and refreshes the observed generation.
func (tx *Tx) Stage(tag string, image oci.Image) (PendingPromotion, error) {
	if !oci.SafeName(tag) {
		return PendingPromotion{}, fmt.Errorf("invalid image tag %q", tag)
	}
	if err := image.Validate(); err != nil {
		return PendingPromotion{}, err
	}
	key := image.Manifest.Digest
	tx.State.Images[key] = image
	var base uint64
	if prior, ok := tx.State.Refs[tag]; ok {
		base = prior.Generation
	}
	staged := PendingPromotion{
		Tag: tag, Manifest: key, BaseGeneration: base, Generation: tx.State.Generation + 1,
	}
	tx.State.Promotions[tag] = staged
	return staged, tx.Commit()
}

// Promote moves a tag to its staged candidate in one generation. It fails with
// ErrGenerationConflict when the tag generation observed at staging is no
// longer current, so two operators promoting from the same old generation
// cannot both succeed. The full target chain must already have ready roots.
func (tx *Tx) Promote(tag string) (RefBinding, PendingPromotion, error) {
	staged, ok := tx.State.Promotions[tag]
	if !ok {
		return RefBinding{}, PendingPromotion{}, fmt.Errorf("%w: staged promotion %q", oci.ErrNotFound, tag)
	}
	current, exists := tx.State.Refs[tag]
	if (exists && current.Generation != staged.BaseGeneration) || (!exists && staged.BaseGeneration != 0) {
		return RefBinding{}, PendingPromotion{}, fmt.Errorf("%w: tag %q moved since staging", ErrGenerationConflict, tag)
	}
	image := tx.State.Images[staged.Manifest]
	chain, err := oci.Chain(image.Diffs)
	if err != nil {
		return RefBinding{}, PendingPromotion{}, err
	}
	if _, ready := tx.State.Snapshots[chain]; !ready {
		return RefBinding{}, PendingPromotion{}, fmt.Errorf("%w: staged root %s is not ready", oci.ErrNotFound, chain)
	}
	delete(tx.State.Promotions, tag)
	binding := RefBinding{Tag: tag, Generation: tx.State.Generation + 1, Manifest: staged.Manifest}
	tx.State.Refs[tag] = binding
	return binding, staged, tx.Commit()
}

// AbortPromotion discards a staged candidate without touching the live tag.
func (tx *Tx) AbortPromotion(tag string) (bool, error) {
	if _, ok := tx.State.Promotions[tag]; !ok {
		return false, nil
	}
	delete(tx.State.Promotions, tag)
	return true, tx.Commit()
}

func (tx *Tx) Prepare(chain, parent, diff, manifest oci.Digest) (PreparedUnpack, error) {
	if tx.State.hasRoot(chain) || parent != "" && !tx.State.hasRoot(parent) {
		return PreparedUnpack{}, fmt.Errorf("cannot prepare chain %s with parent %s", chain, parent)
	}
	token, err := Token("root")
	if err != nil {
		return PreparedUnpack{}, err
	}
	item := PreparedUnpack{
		Chain: chain, Parent: parent, DiffID: diff, Token: token, Manifest: manifest, Generation: tx.State.Generation + 1,
	}
	tx.State.Prepared[token] = item
	return item, tx.Commit()
}

func (tx *Tx) Ready(prepared PreparedUnpack, inventory oci.Digest) (Snapshot, error) {
	record, found := tx.State.Prepared[prepared.Token]
	if !found || record != prepared || tx.State.hasRoot(prepared.Chain) {
		return Snapshot{}, fmt.Errorf("prepared root no longer matches current catalog")
	}
	ready := Snapshot{
		Chain: prepared.Chain, Parent: prepared.Parent, DiffID: prepared.DiffID, Token: prepared.Token,
		Inventory: inventory, Generation: tx.State.Generation + 1, Policy: Policy, State: "ready",
	}
	delete(tx.State.Prepared, prepared.Token)
	tx.State.Snapshots[ready.Chain] = ready
	return ready, tx.Commit()
}

func (tx *Tx) Retire(chain oci.Digest) (Snapshot, error) {
	ready, ok := tx.State.Snapshots[chain]
	if !ok {
		return Snapshot{}, fmt.Errorf("cannot retire absent root %s", chain)
	}
	delete(tx.State.Snapshots, chain)
	ready.State = "retired"
	tx.State.Retired[ready.Token] = ready
	return ready, tx.Commit()
}

func (tx *Tx) Pin(name string, chain oci.Digest) error {
	if !oci.SafeName(name) || !tx.State.hasRoot(chain) {
		return fmt.Errorf("invalid pin name or root")
	}
	if previous, ok := tx.State.Pins[name]; ok {
		if previous == chain {
			return nil
		}
		return fmt.Errorf("pin %q already exists", name)
	}
	tx.State.Pins[name] = chain
	return tx.Commit()
}

func (tx *Tx) Unpin(name string) (bool, error) {
	if _, ok := tx.State.Pins[name]; !ok {
		return false, nil
	}
	delete(tx.State.Pins, name)
	return true, tx.Commit()
}
