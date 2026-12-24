package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/storage/drivers"
)

func TestMarkIncomingInstance(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("INCUS_DIR", dir)

	b := &backend{name: "lab"}
	vol := drivers.NewVolume(nil, "lab", drivers.VolumeTypeVM, drivers.ContentTypeFS, "proj_inst", nil, nil)

	marker, err := b.markIncomingInstance(vol, instancetype.VM, "proj", "inst", drivers.VolumeTypeVM, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(dir, "storage-incoming", "lab_proj_inst")
	if marker != want {
		t.Fatalf("marker %q, want %q", marker, want)
	}

	content, err := os.ReadFile(marker)
	if err != nil || string(content) != "inst\n" {
		t.Fatalf("marker content %q: %v", content, err)
	}

	// Another pool's transfer of the same instance has its own marker.
	other := &backend{name: "fast"}
	if other.incomingMarkerPath("proj_inst") == marker {
		t.Fatal("pools share a marker")
	}
}
