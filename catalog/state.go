// Package catalog publishes complete v1 repository generations.
package catalog

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"layerstitch/oci"
)

const Version = 1
const Policy = "linux-copy-v1"
const MaxRecords = 100000

// ErrGenerationConflict reports that a staged promotion was based on a tag
// generation that another writer has already superseded.
var ErrGenerationConflict = errors.New("catalog tag generation conflict")

type RefBinding struct {
	Tag        string     `json:"tag"`
	Generation uint64     `json:"generation"`
	Manifest   oci.Digest `json:"manifest"`
}

// PendingPromotion is a fully imported image staged for a tag while the tag
// itself keeps serving its previous generation. BaseGeneration is the tag
// generation the staging observed; promotion only succeeds while it is still
// current.
type PendingPromotion struct {
	Tag            string     `json:"tag"`
	Manifest       oci.Digest `json:"manifest"`
	BaseGeneration uint64     `json:"baseGeneration"`
	Generation     uint64     `json:"generation"`
}

type Snapshot struct {
	Chain      oci.Digest `json:"chain"`
	Parent     oci.Digest `json:"parent,omitempty"`
	DiffID     oci.Digest `json:"diffID,omitempty"`
	Policy     string     `json:"policy"`
	Token      string     `json:"dirToken"`
	Inventory  oci.Digest `json:"inventoryDigest"`
	Generation uint64     `json:"generation"`
	State      string     `json:"state"`
}

type PreparedUnpack struct {
	Chain      oci.Digest `json:"chain"`
	Parent     oci.Digest `json:"parent,omitempty"`
	DiffID     oci.Digest `json:"diffID,omitempty"`
	Token      string     `json:"dirToken"`
	Manifest   oci.Digest `json:"manifest"`
	Generation uint64     `json:"generation"`
}

type ViewLease struct {
	Token              string     `json:"token"`
	Chain              oci.Digest `json:"chain"`
	SnapshotToken      string     `json:"snapshotToken"`
	SnapshotGeneration uint64     `json:"snapshotGeneration"`
	CreatedNS          int64      `json:"createdNS"`
	ExpiresNS          int64      `json:"expiresNS"`
}

func (l ViewLease) Active(now time.Time) bool {
	return l.ExpiresNS > now.UnixNano()
}

type State struct {
	Version    int                         `json:"version"`
	Generation uint64                      `json:"generation"`
	Refs       map[string]RefBinding       `json:"refs"`
	Images     map[oci.Digest]oci.Image    `json:"images"`
	Snapshots  map[oci.Digest]Snapshot     `json:"snapshots"`
	Prepared   map[string]PreparedUnpack   `json:"prepared"`
	Retired    map[string]Snapshot         `json:"retired"`
	Views      map[string]ViewLease        `json:"views"`
	Pins       map[string]oci.Digest       `json:"pins"`
	Promotions map[string]PendingPromotion `json:"promotions,omitempty"`
}

func newState() State {
	return State{
		Version: Version, Refs: map[string]RefBinding{}, Images: map[oci.Digest]oci.Image{},
		Snapshots: map[oci.Digest]Snapshot{}, Prepared: map[string]PreparedUnpack{}, Retired: map[string]Snapshot{},
		Views: map[string]ViewLease{}, Pins: map[string]oci.Digest{}, Promotions: map[string]PendingPromotion{},
	}
}

func ValidToken(token string) bool {
	prefix, id, ok := strings.Cut(token, "-")
	if !ok || prefix != "root" && prefix != "view" || len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func ValidRootToken(token string) bool {
	return ValidToken(token) && strings.HasPrefix(token, "root-")
}

func checkLink(chain, parent, diff oci.Digest) bool {
	if chain == oci.EmptyChain {
		return parent == "" && diff == ""
	}
	if !diff.Valid() || parent == oci.EmptyChain || parent != "" && !parent.Valid() {
		return false
	}
	return chain.Valid() && oci.Extend(parent, diff) == chain
}

func (s State) Validate() error {
	if s.Version != Version || s.Refs == nil || s.Images == nil || s.Snapshots == nil || s.Prepared == nil ||
		s.Retired == nil || s.Views == nil || s.Pins == nil || s.Promotions == nil {
		return fmt.Errorf("invalid catalog v1 header")
	}
	size := len(s.Refs) + len(s.Images) + len(s.Snapshots) + len(s.Prepared) + len(s.Retired) + len(s.Views) + len(s.Pins) + len(s.Promotions)
	if size > MaxRecords {
		return fmt.Errorf("catalog entry limit exceeded")
	}
	for tag, entry := range s.Refs {
		if !oci.SafeName(tag) || entry.Tag != tag || !s.knownImage(entry.Manifest) || !s.validGeneration(entry.Generation) {
			return fmt.Errorf("invalid reference %q", tag)
		}
	}
	for tag, staged := range s.Promotions {
		if !oci.SafeName(tag) || staged.Tag != tag || !s.knownImage(staged.Manifest) ||
			!s.validGeneration(staged.Generation) || !s.validRefGeneration(staged.BaseGeneration) {
			return fmt.Errorf("invalid staged promotion %q", tag)
		}
	}
	for id, image := range s.Images {
		if id != image.Manifest.Digest {
			return fmt.Errorf("invalid image identity %q", id)
		}
		if err := image.Validate(); err != nil {
			return err
		}
	}
	if err := s.validateRoots(); err != nil {
		return err
	}
	for name, chain := range s.Pins {
		if !oci.SafeName(name) || !s.hasRoot(chain) {
			return fmt.Errorf("invalid snapshot pin %q", name)
		}
	}
	for token, lease := range s.Views {
		if !ValidToken(token) || !strings.HasPrefix(token, "view-") || lease.Token != token || !lease.Chain.Valid() ||
			!ValidRootToken(lease.SnapshotToken) || !s.validGeneration(lease.SnapshotGeneration) ||
			lease.CreatedNS <= 0 || lease.ExpiresNS <= lease.CreatedNS {
			return fmt.Errorf("invalid view lease %q", token)
		}
	}
	return nil
}

func (s State) validateRoots() error {
	tokens := map[string]bool{}
	for chain, snapshot := range s.Snapshots {
		if chain != snapshot.Chain || !s.readyValid(snapshot, "ready") || tokens[snapshot.Token] ||
			snapshot.Parent != "" && !s.hasRoot(snapshot.Parent) {
			return fmt.Errorf("invalid ready root %s", chain)
		}
		tokens[snapshot.Token] = true
	}
	for token, snapshot := range s.Retired {
		if token != snapshot.Token || !s.readyValid(snapshot, "retired") || tokens[token] {
			return fmt.Errorf("invalid retired root %s", token)
		}
		tokens[token] = true
	}
	for token, candidate := range s.Prepared {
		if token != candidate.Token || !ValidRootToken(token) || tokens[token] ||
			!s.validGeneration(candidate.Generation) || !s.knownImage(candidate.Manifest) ||
			!checkLink(candidate.Chain, candidate.Parent, candidate.DiffID) {
			return fmt.Errorf("invalid prepared root %s", token)
		}
		tokens[token] = true
	}
	return nil
}

func (s State) readyValid(record Snapshot, status string) bool {
	return record.State == status && record.Policy == Policy && ValidRootToken(record.Token) &&
		record.Inventory.Valid() && s.validGeneration(record.Generation) &&
		checkLink(record.Chain, record.Parent, record.DiffID)
}

func (s State) validGeneration(v uint64) bool {
	return v > 0 && v <= s.Generation
}

// validRefGeneration accepts the zero generation, which denotes a tag that did
// not exist when a promotion was staged, plus committed generations.
func (s State) validRefGeneration(v uint64) bool {
	return v == 0 || s.validGeneration(v)
}

func (s State) knownImage(key oci.Digest) bool {
	_, ok := s.Images[key]
	return ok
}

func (s State) hasRoot(chain oci.Digest) bool {
	_, ok := s.Snapshots[chain]
	return ok
}

func (s State) Image(tag string) (RefBinding, oci.Image, error) {
	binding, ok := s.Refs[tag]
	if !ok {
		return RefBinding{}, oci.Image{}, fmt.Errorf("%w: image tag %q", oci.ErrNotFound, tag)
	}
	return binding, s.Images[binding.Manifest], nil
}

func (s State) Tags() []string {
	tags := make([]string, 0, len(s.Refs))
	for name := range s.Refs {
		tags = append(tags, name)
	}
	sort.Strings(tags)
	return tags
}

func (s State) ImageChain(tag string) (oci.Digest, error) {
	_, image, err := s.Image(tag)
	if err != nil {
		return "", err
	}
	return oci.Chain(image.Diffs)
}

// Promotion returns the image staged for a tag without moving the tag itself.
func (s State) Promotion(tag string) (PendingPromotion, oci.Image, error) {
	staged, ok := s.Promotions[tag]
	if !ok {
		return PendingPromotion{}, oci.Image{}, fmt.Errorf("%w: staged promotion %q", oci.ErrNotFound, tag)
	}
	return staged, s.Images[staged.Manifest], nil
}

func (s State) HasPromotion(tag string) bool {
	_, ok := s.Promotions[tag]
	return ok
}

// PendingTags lists tags with a staged promotion in stable order.
func (s State) PendingTags() []string {
	tags := make([]string, 0, len(s.Promotions))
	for name := range s.Promotions {
		tags = append(tags, name)
	}
	sort.Strings(tags)
	return tags
}
