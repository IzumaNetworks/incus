package drivers

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/shared/api"
)

func TestK7dClearBootKeys(t *testing.T) {
	config := map[string]string{
		k7dKeyVMID:       "vm-1-0",
		k7dKeyPaused:     "true",
		k7dKeyCID:        "7",
		k7dKeySandboxID:  "iabc_default",
		"volatile.uuid":  "abc",
		"vm.driver":      "k7d",
		"user.something": "kept",
	}

	clearBootKeys(config)

	for _, key := range k7dBootKeys {
		_, ok := config[key]
		if ok {
			t.Fatalf("%s survived", key)
		}
	}

	for _, key := range []string{k7dKeySandboxID, "volatile.uuid", "vm.driver", "user.something"} {
		_, ok := config[key]
		if !ok {
			t.Fatalf("%s was removed", key)
		}
	}
}

func TestK7dExportMetadata(t *testing.T) {
	d := &k7d{architectureName: "x86_64"}
	dir := t.TempDir()

	// Without a metadata.yaml the image still names the k7d driver.
	expiry := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	meta, err := d.exportMetadata(dir, map[string]string{"os": "Ubuntu"}, expiry)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Architecture != "x86_64" || meta.Properties["requirements.vm_driver"] != "k7d" || meta.Properties["os"] != "Ubuntu" || meta.ExpiryDate != expiry.Unix() {
		t.Fatalf("metadata without a file: %+v", meta)
	}

	// The volume's metadata.yaml keeps its templates and properties; the k7d requirement wins.
	content := "architecture: aarch64\nproperties:\n  description: base\n  requirements.vm_driver: qemu\ntemplates:\n  /etc/hostname:\n    when: [create]\n    template: hostname.tpl\n"
	err = os.WriteFile(filepath.Join(dir, "metadata.yaml"), []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	meta, err = d.exportMetadata(dir, nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if meta.Architecture != "x86_64" || meta.Properties["description"] != "base" || meta.Properties["requirements.vm_driver"] != "k7d" || meta.ExpiryDate != 0 {
		t.Fatalf("metadata from the file: %+v", meta)
	}

	if meta.Templates["/etc/hostname"] == nil || meta.Templates["/etc/hostname"].Template != "hostname.tpl" {
		t.Fatalf("templates: %+v", meta.Templates)
	}

	// A broken metadata.yaml is an error.
	err = os.WriteFile(filepath.Join(dir, "metadata.yaml"), []byte("properties: [\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = d.exportMetadata(dir, nil, time.Time{})
	if err == nil {
		t.Fatal("broken metadata.yaml accepted")
	}
}

func TestK7dStatefulRefused(t *testing.T) {
	d := &k7d{}

	err := d.CheckCapability(instance.CapabilityStatefulState)
	if !isK7dUnsupported(err) {
		t.Fatalf("capability: %v", err)
	}

	err = d.Snapshot("snap0", time.Time{}, true)
	if !isK7dUnsupported(err) {
		t.Fatalf("stateful snapshot: %v", err)
	}

	err = d.Restore(nil, true, false)
	if !isK7dUnsupported(err) {
		t.Fatalf("stateful restore: %v", err)
	}

	err = d.MigrateSend(instance.MigrateSendArgs{MigrateArgs: instance.MigrateArgs{Live: true}})
	if !isK7dUnsupported(err) {
		t.Fatalf("live migrate send: %v", err)
	}

	err = d.MigrateReceive(instance.MigrateReceiveArgs{MigrateArgs: instance.MigrateArgs{Live: true}})
	if !isK7dUnsupported(err) {
		t.Fatalf("live migrate receive: %v", err)
	}

	err = d.Rebuild(nil, nil)
	if !isK7dUnsupported(err) {
		t.Fatalf("empty rebuild: %v", err)
	}

	err = d.Rebuild(&api.Image{ImagePut: api.ImagePut{Properties: map[string]string{"requirements.vm_driver": "qemu"}}}, nil)
	if !api.StatusErrorCheck(err, http.StatusBadRequest) {
		t.Fatalf("rebuild from a QEMU image: %v", err)
	}
}
