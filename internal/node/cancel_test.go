package node_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"layerstitch/catalog"
	"layerstitch/oci"
	"layerstitch/reclaim"
	"layerstitch/views"
)

// TestStreamingCancelLeavesRootUnreadyAndRetriesIdentically checks that a
// cancelled streaming unpack never publishes a ready root, leaves no expanded
// scratch behind, and that a retry produces the same recorded root as the
// materialized implementation would.
func TestStreamingCancelLeavesRootUnreadyAndRetriesIdentically(t *testing.T) {
	ctx := context.Background()
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	stop := errors.New("cancel during build")
	n.Roots.BeforeReady = func(context.Context, catalog.PreparedUnpack) error { return stop }
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, stop) {
		t.Fatalf("fault not seen: %v", err)
	}
	status, err := n.Status(ctx)
	if err != nil || status.Snapshots != 0 || status.Prepared == 0 {
		t.Fatalf("cancelled build published ready state %+v %v", status, err)
	}
	if _, err := n.ViewService().Open(ctx, views.Target{Tag: "app"}, 0); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("cancelled root visible: %v", err)
	}
	if used := scratchUsage(t, n.Catalog.Directory); used != 0 {
		t.Fatalf("cancelled stream left %d scratch bytes", used)
	}
	// Emulate leftovers a cancelled materialized build could leave, then prove
	// cleanup drains them without touching prepared roots.
	scratch, err := os.CreateTemp(n.Roots.Scratch(), "layer-*.tar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scratch.Write(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	scratch.Close()
	if _, err := n.Collector().Collect(ctx, reclaim.Policy{}); err != nil {
		t.Fatal(err)
	}
	if used := scratchUsage(t, n.Catalog.Directory); used != 0 {
		t.Fatalf("scratch cleanup retained %d bytes", used)
	}
	n.Roots.BeforeReady = nil
	retried, err := n.Unpack(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if !retried.Layers[0].Streaming || retried.Layers[0].ExtraReads != 1 {
		t.Fatalf("retry receipt %+v", retried.Layers[0])
	}
	n2, _, path2 := nodeWithFixture(t)
	importImage(t, n2, path2, "amd64", "app", "linux/amd64")
	if digest := materializedInventory(t, n2, "app"); digest != retried.Layers[0].Inventory {
		t.Fatalf("retry inventory %s differs from materialized %s", retried.Layers[0].Inventory, digest)
	}
	if _, err := n.Inspect(ctx, views.Target{Tag: "app"}, true); err != nil {
		t.Fatal(err)
	}
}

// TestStreamingCancelMidReplayLeavesNoReadyRoot cancels while the replay is
// moving bytes and checks that only the private stage is discarded.
func TestStreamingCancelMidReplayLeavesNoReadyRoot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	n, _, path := nodeWithFixture(t)
	importImage(t, n, path, "amd64", "app", "linux/amd64")
	var once bool
	n.Decoder.AfterDecode = func(context.Context, oci.Descriptor) error {
		if !once {
			once = true
			cancel()
		}
		return nil
	}
	if _, err := n.Unpack(ctx, "app"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	status, err := n.Status(context.Background())
	if err != nil || status.Snapshots != 0 {
		t.Fatalf("cancelled replay published %+v %v", status, err)
	}
	if used := scratchUsage(t, n.Catalog.Directory); used != 0 {
		t.Fatalf("cancelled replay left %d scratch bytes", used)
	}
	if _, err := n.Unpack(context.Background(), "app"); err != nil {
		t.Fatal(err)
	}
}
