package catalog

import (
	"encoding/json"
	"testing"
	"time"

	"layerstitch/oci"
)

func TestRootKeyRoundTrip(t *testing.T) {
	chain := oci.Sum([]byte("chain"))
	cases := []struct {
		policy string
		key    RootKey
	}{
		{PolicyV1, RootKey(chain)},
		{PolicyEpoch, RootKey(PolicyEpoch + "|" + string(chain))},
	}
	for _, tc := range cases {
		key := Key(tc.policy, chain)
		if key != tc.key {
			t.Fatalf("Key(%q) = %q, want %q", tc.policy, key, tc.key)
		}
		if key.Policy() != tc.policy || key.Chain() != chain {
			t.Fatalf("round trip %q -> (%q,%q)", key, key.Policy(), key.Chain())
		}
		if !key.Valid() {
			t.Fatalf("key %q invalid", key)
		}
		parsed, err := ParseRootKey(string(key))
		if err != nil || parsed != key {
			t.Fatalf("parse %q: %q %v", key, parsed, err)
		}
	}
	for _, bad := range []string{"", "sha256:zzz", "linux-copy-v2|bad", "unknown|" + string(chain), "linux-copy-v1|" + string(chain)} {
		if _, err := ParseRootKey(bad); err == nil {
			t.Fatalf("accepted invalid key %q", bad)
		}
	}
}

func TestPolicyValidationDefaultsToV1(t *testing.T) {
	if NormalizePolicy("") != PolicyV1 {
		t.Fatal("empty policy must default to v1")
	}
	for _, policy := range []string{"", PolicyV1, PolicyEpoch} {
		if !ValidPolicy(policy) {
			t.Fatalf("policy %q rejected", policy)
		}
	}
	if ValidPolicy("linux-copy-v3") {
		t.Fatal("unknown policy accepted")
	}
	if !EpochPolicy(PolicyEpoch) || EpochPolicy(PolicyV1) || EpochPolicy("") {
		t.Fatal("epoch policy classification")
	}
}

func TestLegacyCatalogDecodes(t *testing.T) {
	// A minimal catalog written before policy tagging: bare-string pins, no
	// policy on views or prepared attempts, and a bare-ChainID snapshot key.
	chain := oci.Sum([]byte("base"))
	legacy := `{
		"version": 1,
		"generation": 3,
		"refs": {},
		"images": {},
		"snapshots": {
			"` + string(chain) + `": {
				"chain": "` + string(chain) + `",
				"diffID": "` + string(chain) + `",
				"policy": "linux-copy-v1",
				"dirToken": "root-0123456789abcdef0123456789abcdef",
				"inventoryDigest": "` + string(oci.Sum([]byte("inventory"))) + `",
				"generation": 2,
				"state": "ready"
			}
		},
		"prepared": {},
		"retired": {},
		"views": {
			"view-0123456789abcdef0123456789abcdef": {
				"token": "view-0123456789abcdef0123456789abcdef",
				"chain": "` + string(chain) + `",
				"snapshotToken": "root-0123456789abcdef0123456789abcdef",
				"snapshotGeneration": 2,
				"createdNS": 1,
				"expiresNS": 2
			}
		},
		"pins": {
			"legacy": "` + string(chain) + `"
		}
	}`
	var state State
	if err := json.Unmarshal([]byte(legacy), &state); err != nil {
		t.Fatalf("decode legacy catalog: %v", err)
	}
	if err := state.Validate(); err != nil {
		t.Fatalf("legacy catalog failed validation: %v", err)
	}
	pin := state.Pins["legacy"]
	if pin.Chain != chain || NormalizePolicy(pin.Policy) != PolicyV1 {
		t.Fatalf("legacy pin %+v", pin)
	}
	if _, ok := state.Root(PolicyV1, chain); !ok {
		t.Fatal("legacy root not addressable as v1")
	}
	view := state.Views["view-0123456789abcdef0123456789abcdef"]
	if NormalizePolicy(view.Policy) != PolicyV1 || !view.Active(plainTime(1)) {
		t.Fatalf("legacy view %+v", view)
	}
}

func plainTime(ns int64) time.Time {
	return time.Unix(0, ns)
}
