// Package catalog publishes complete v1 repository generations.
package catalog

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"layerstitch/oci"
)

const Version = 1

// Materialization policies. Both policies apply the same changesets and record
// the same contents, modes, ownership, xattrs and link groups. They differ only
// in timestamps:
//
//   - PolicyV1 preserves every timestamp carried by the layer tar stream.
//   - PolicyEpoch normalizes every recorded and physical mtime to the Unix epoch
//     so that equivalent images produce byte-stable metadata on any host.
//
// The logical OCI ChainID is identical under both policies. Roots are selected
// by the pair (policy, ChainID), so one image may have one ready root per policy.
const (
	PolicyV1    = "linux-copy-v1"
	PolicyEpoch = "linux-copy-v2"
	// Policy is the historical, default policy name kept for compatibility.
	Policy = PolicyV1
)

const MaxRecords = 100000

// NormalizePolicy treats an empty policy as the historical v1 policy. Older
// catalogs contain leases and prepared attempts without an explicit policy.
func NormalizePolicy(policy string) string {
	if policy == "" {
		return PolicyV1
	}
	return policy
}

func ValidPolicy(policy string) bool {
	policy = NormalizePolicy(policy)
	return policy == PolicyV1 || policy == PolicyEpoch
}

// EpochPolicy reports whether the policy normalizes timestamps to the epoch.
func EpochPolicy(policy string) bool {
	return NormalizePolicy(policy) == PolicyEpoch
}

type RefBinding struct {
	Tag        string     `json:"tag"`
	Generation uint64     `json:"generation"`
	Manifest   oci.Digest `json:"manifest"`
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
	Policy     string     `json:"policy,omitempty"`
	Token      string     `json:"dirToken"`
	Manifest   oci.Digest `json:"manifest"`
	Generation uint64     `json:"generation"`
}

type ViewLease struct {
	Token              string     `json:"token"`
	Chain              oci.Digest `json:"chain"`
	Policy             string     `json:"policy,omitempty"`
	SnapshotToken      string     `json:"snapshotToken"`
	SnapshotGeneration uint64     `json:"snapshotGeneration"`
	CreatedNS          int64      `json:"createdNS"`
	ExpiresNS          int64      `json:"expiresNS"`
}

// RootKey identifies one ready root variant. The historical v1 policy keeps the
// bare ChainID as its key so that existing catalogs and leases remain valid; a
// second policy prefixes the key with its name.
type RootKey string

func Key(policy string, chain oci.Digest) RootKey {
	policy = NormalizePolicy(policy)
	if policy == PolicyV1 {
		return RootKey(chain)
	}
	return RootKey(policy + "|" + string(chain))
}

func (k RootKey) Policy() string {
	text := string(k)
	policy, _, found := strings.Cut(text, "|")
	if !found {
		return PolicyV1
	}
	return NormalizePolicy(policy)
}

func (k RootKey) Chain() oci.Digest {
	text := string(k)
	_, chain, found := strings.Cut(text, "|")
	if !found {
		return oci.Digest(text)
	}
	return oci.Digest(chain)
}

func (k RootKey) Valid() bool {
	text := string(k)
	policy, chainText, found := strings.Cut(text, "|")
	if !found {
		return oci.Digest(text).Valid()
	}
	policy = NormalizePolicy(policy)
	if !ValidPolicy(policy) || !oci.Digest(chainText).Valid() {
		return false
	}
	return text == string(Key(policy, oci.Digest(chainText)))
}

// ParseRootKey accepts either a bare ChainID (the v1 policy) or a policy-prefixed
// key, and rejects keys that do not round-trip.
func ParseRootKey(text string) (RootKey, error) {
	key := RootKey(text)
	if !key.Valid() {
		return "", fmt.Errorf("invalid root key %q", text)
	}
	return key, nil
}

func (l ViewLease) Active(now time.Time) bool {
	return l.ExpiresNS > now.UnixNano()
}

type State struct {
	Version    int                       `json:"version"`
	Generation uint64                    `json:"generation"`
	Refs       map[string]RefBinding     `json:"refs"`
	Images     map[oci.Digest]oci.Image  `json:"images"`
	Snapshots  map[RootKey]Snapshot      `json:"snapshots"`
	Prepared   map[string]PreparedUnpack `json:"prepared"`
	Retired    map[string]Snapshot       `json:"retired"`
	Views      map[string]ViewLease      `json:"views"`
	Pins       map[string]Pin            `json:"pins"`
}

// Pin names an exact ready root variant. Empty Policy means the historical v1
// policy so that catalogs written before policy tagging still decode.
type Pin struct {
	Chain  oci.Digest `json:"chain"`
	Policy string     `json:"policy,omitempty"`
}

func (p Pin) Key() RootKey { return Key(p.Policy, p.Chain) }

// UnmarshalJSON accepts both the historical bare ChainID value and the tagged
// object form, so catalogs written before policy tagging remain readable.
func (p *Pin) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*p = Pin{Chain: oci.Digest(text)}
		return nil
	}
	type plain Pin
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*p = Pin(value)
	return nil
}

func newState() State {
	return State{
		Version: Version, Refs: map[string]RefBinding{}, Images: map[oci.Digest]oci.Image{},
		Snapshots: map[RootKey]Snapshot{}, Prepared: map[string]PreparedUnpack{}, Retired: map[string]Snapshot{},
		Views: map[string]ViewLease{}, Pins: map[string]Pin{},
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
		s.Retired == nil || s.Views == nil || s.Pins == nil {
		return fmt.Errorf("invalid catalog v1 header")
	}
	size := len(s.Refs) + len(s.Images) + len(s.Snapshots) + len(s.Prepared) + len(s.Retired) + len(s.Views) + len(s.Pins)
	if size > MaxRecords {
		return fmt.Errorf("catalog entry limit exceeded")
	}
	for tag, entry := range s.Refs {
		if !oci.SafeName(tag) || entry.Tag != tag || !s.knownImage(entry.Manifest) || !s.validGeneration(entry.Generation) {
			return fmt.Errorf("invalid reference %q", tag)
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
	for name, pin := range s.Pins {
		if !oci.SafeName(name) || !ValidPolicy(pin.Policy) || !s.hasRoot(pin.Key()) {
			return fmt.Errorf("invalid snapshot pin %q", name)
		}
	}
	for token, lease := range s.Views {
		if !ValidToken(token) || !strings.HasPrefix(token, "view-") || lease.Token != token || !lease.Chain.Valid() ||
			!ValidPolicy(lease.Policy) || !ValidRootToken(lease.SnapshotToken) || !s.validGeneration(lease.SnapshotGeneration) ||
			lease.CreatedNS <= 0 || lease.ExpiresNS <= lease.CreatedNS {
			return fmt.Errorf("invalid view lease %q", token)
		}
	}
	return nil
}

func (s State) validateRoots() error {
	tokens := map[string]bool{}
	for key, snapshot := range s.Snapshots {
		policy := NormalizePolicy(snapshot.Policy)
		if !key.Valid() || key != Key(policy, snapshot.Chain) || !s.readyValid(snapshot, "ready") ||
			tokens[snapshot.Token] || snapshot.Parent != "" && !s.hasRoot(Key(policy, snapshot.Parent)) {
			return fmt.Errorf("invalid ready root %s", key)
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
			!ValidPolicy(candidate.Policy) || !checkLink(candidate.Chain, candidate.Parent, candidate.DiffID) {
			return fmt.Errorf("invalid prepared root %s", token)
		}
		tokens[token] = true
	}
	return nil
}

func (s State) readyValid(record Snapshot, status string) bool {
	return record.State == status && ValidPolicy(record.Policy) && ValidRootToken(record.Token) &&
		record.Inventory.Valid() && s.validGeneration(record.Generation) &&
		checkLink(record.Chain, record.Parent, record.DiffID)
}

func (s State) validGeneration(v uint64) bool {
	return v > 0 && v <= s.Generation
}

func (s State) knownImage(key oci.Digest) bool {
	_, ok := s.Images[key]
	return ok
}

func (s State) hasRoot(key RootKey) bool {
	_, ok := s.Snapshots[key]
	return ok
}

// Root looks up one exact ready root variant.
func (s State) Root(policy string, chain oci.Digest) (Snapshot, bool) {
	root, ok := s.Snapshots[Key(policy, chain)]
	return root, ok
}

// RootsFor returns every ready variant of one logical ChainID, ordered by policy.
func (s State) RootsFor(chain oci.Digest) []Snapshot {
	result := []Snapshot{}
	for key, root := range s.Snapshots {
		if key.Chain() == chain {
			result = append(result, root)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Policy < result[j].Policy })
	return result
}

// SelectRoot picks the ready variant matching a requested policy. Without a
// request it prefers the historical v1 variant when present, otherwise the newest
// variant, so a converted store keeps serving the original root by default.
func (s State) SelectRoot(policy string, chain oci.Digest) (Snapshot, bool) {
	if policy != "" {
		return s.Root(policy, chain)
	}
	roots := s.RootsFor(chain)
	if len(roots) == 0 {
		return Snapshot{}, false
	}
	for _, root := range roots {
		if NormalizePolicy(root.Policy) == PolicyV1 {
			return root, true
		}
	}
	best := roots[0]
	for _, root := range roots[1:] {
		if root.Generation > best.Generation {
			best = root
		}
	}
	return best, true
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
