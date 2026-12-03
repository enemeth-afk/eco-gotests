//go:build unit_test

package transform

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

func TestScaleEditsStayInsideMiddleWorker(t *testing.T) {
	const prefix = `kind: ClusterInstance
spec:
  nodes:
  - hostName: before.example.test
    role: master
`
	const worker = `  - hostName: target.example.test
    role: worker
    extraAnnotations:
      BareMetalHost:
        inspect.metal3.io: disabled
`
	const suffix = `
  # Keep this comment next to the following worker.
  - hostName: after.example.test
    role: worker
    extraAnnotations:
      BareMetalHost:
        inspect.metal3.io: disabled
    pruneManifests:
    - apiVersion: metal3.io/v1alpha1
      kind: BareMetalHost
  pullSecretRef:
    name: pull-secret
`
	const target = "target.example.test"
	content := prefix + worker + suffix
	saved, err := ExtractWorkerBlock(content, target)
	if err != nil || saved.Text != worker {
		t.Fatalf("extracted %q, err = %v; want only the target node", saved.Text, err)
	}

	annotated, err := PrepAnnotate(content, target)
	if err != nil || !strings.HasPrefix(annotated, prefix) || !strings.HasSuffix(annotated, suffix) {
		t.Fatalf("annotation touched a neighboring node: %v\n%s", err, annotated)
	}

	pruned, err := PrepPrune(annotated, target)
	if err != nil || !strings.HasPrefix(pruned, prefix) || !strings.HasSuffix(pruned, suffix) {
		t.Fatalf("prune touched a neighboring node: %v\n%s", err, pruned)
	}

	removed, err := RemoveWorkerBlock(pruned, target)
	if err != nil || removed != prefix+suffix {
		t.Fatalf("removed more than the intended worker: %v\n%s", err, removed)
	}

	readded, err := ReAddWorkerBlock(removed, saved, target)
	if err != nil || readded != content {
		t.Fatalf("did not restore the worker at its original position: %v\n%s", err, readded)
	}

	if _, err := RemoveWorkerBlock(content, "before.example.test"); err == nil {
		t.Fatal("remove accepted a control-plane node")
	}
}

func TestWorkerStaticIPs(t *testing.T) {
	worker, err := ExtractWorkerBlock(loadFixture(t, fixtureCI), testWorkerHostname)
	if err != nil {
		t.Fatal(err)
	}

	ips, err := worker.StaticIPs()
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("192.168.34.35") {
		t.Fatalf("worker addresses = %v, %v; want only the declared node IP", ips, err)
	}
}

const (
	testWorkerHostname = "worker-1.oai-cwl.ebc3.bos2.lab"
	fixtureCI          = "testdata/clusterinstance.yaml"
	fixtureHFS         = "testdata/host-firmware-settings.yaml"
)

// loadFixture reads a testdata file.
func loadFixture(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read fixture %s: %v", path, err)
	}

	return string(content)
}

// TestExtractWorkerBlock verifies that extraction returns the exact worker node block,
// bounded by the node list-item marker and the cluster-level pullSecretRef.
func TestExtractWorkerBlock(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	block, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	if !strings.HasPrefix(block.Text, "  - automatedCleaningMode: metadata\n") {
		t.Errorf("extracted block does not start at the node list-item marker")
	}

	if !strings.Contains(block.Text, "hostName: "+testWorkerHostname) {
		t.Errorf("extracted block does not contain the worker hostName")
	}

	if !strings.Contains(block.Text, "bmcAddress: idrac-virtualmedia://192.168.34.241/") {
		t.Errorf("extracted block does not contain the worker bmcAddress")
	}

	if strings.Contains(block.Text, "pullSecretRef") {
		t.Errorf("extracted block must not contain the cluster-level pullSecretRef")
	}
}

// TestExtractWorkerBlockNotFound verifies the failure on an unknown host.
func TestExtractWorkerBlockNotFound(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	if _, err := ExtractWorkerBlock(content, "worker-42.example.com"); err == nil {
		t.Fatal("expected an error for an unknown worker hostname")
	}
}

// TestPrepAnnotate verifies commit A of the documented flow: exactly the BMAC
// remove-agent annotation is added, nothing else changes (no pruneManifests yet).
func TestPrepAnnotate(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	if got := strings.Count(annotated, removeAgentAnnotation); got != 1 {
		t.Errorf("remove-agent annotation count = %d, want 1", got)
	}

	if strings.Contains(annotated, "pruneManifests") {
		t.Error("commit A must not add pruneManifests")
	}

	// Only additive: nothing from the original content may disappear.
	for _, line := range strings.Split(content, "\n") {
		if line == "" {
			continue
		}

		if strings.Count(content, line) != strings.Count(annotated, line) {
			t.Errorf("original line %q count changed: %d -> %d",
				line, strings.Count(content, line), strings.Count(annotated, line))
		}
	}
}

// TestPrepAnnotateIdempotencyGuard verifies a second annotate fails instead of duplicating.
func TestPrepAnnotateIdempotencyGuard(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	if _, err := PrepAnnotate(annotated, testWorkerHostname); err == nil {
		t.Fatal("expected an error when annotating an already-annotated file")
	}
}

// TestPrepPrune verifies commit B of the documented flow: on an annotated content it
// adds exactly the node-level pruneManifests entry at the tail of the worker block.
func TestPrepPrune(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	pruned, err := PrepPrune(annotated, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepPrune failed: %v", err)
	}

	if got := strings.Count(pruned, removeAgentAnnotation); got != 1 {
		t.Errorf("remove-agent annotation count = %d, want 1 (commit A must survive)", got)
	}

	if got := strings.Count(pruned, "    pruneManifests:\n"); got != 1 {
		t.Errorf("pruneManifests count = %d, want 1", got)
	}

	if !strings.Contains(pruned, "      kind: BareMetalHost\n  pullSecretRef:") {
		t.Errorf("pruneManifests is not inserted at the tail of the last node block")
	}

	// Only additive: nothing from the annotated content may disappear.
	for _, line := range strings.Split(annotated, "\n") {
		if line == "" {
			continue
		}

		if strings.Count(annotated, line) != strings.Count(pruned, line) {
			t.Errorf("annotated line %q count changed: %d -> %d",
				line, strings.Count(annotated, line), strings.Count(pruned, line))
		}
	}
}

// TestPrepPruneSequenceEnforcement verifies that the prune transform refuses to run on
// a content that does not carry the commit-A annotation: the documented flow requires
// annotate -> verify on the live BMH -> prune, in that order.
func TestPrepPruneSequenceEnforcement(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	if _, err := PrepPrune(content, testWorkerHostname); err == nil {
		t.Fatal("expected an error when pruning without the commit-A annotation")
	}
}

// TestPrepPruneIdempotencyGuard verifies a second prune fails instead of duplicating.
func TestPrepPruneIdempotencyGuard(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	annotated, err := PrepAnnotate(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepAnnotate failed: %v", err)
	}

	pruned, err := PrepPrune(annotated, testWorkerHostname)
	if err != nil {
		t.Fatalf("PrepPrune failed: %v", err)
	}

	if _, err := PrepPrune(pruned, testWorkerHostname); err == nil {
		t.Fatal("expected an error when pruning an already-pruned file")
	}
}

// TestRemoveReAddRoundTrip verifies that remove followed by re-add of the saved block
// restores the original file exactly.
func TestRemoveReAddRoundTrip(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	saved, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	removed, err := RemoveWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("RemoveWorkerBlock failed: %v", err)
	}

	if strings.Contains(removed, testWorkerHostname) {
		t.Error("removed content still contains the worker hostname")
	}

	if len(removed) != len(content)-len(saved.Text) {
		t.Errorf("remove did not delete exactly the saved block's bytes")
	}

	readded, err := ReAddWorkerBlock(removed, saved, testWorkerHostname)
	if err != nil {
		t.Fatalf("ReAddWorkerBlock failed: %v", err)
	}

	if readded != content {
		t.Error("remove + re-add round trip does not restore the original content")
	}
}

// TestReAddWorkerBlockAlreadyPresent verifies the guard against double re-add.
func TestReAddWorkerBlockAlreadyPresent(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	saved, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	if _, err := ReAddWorkerBlock(content, saved, testWorkerHostname); err == nil {
		t.Fatal("expected an error when re-adding an already-present worker")
	}
}

// TestFlipFirmwareValues verifies the values flip in the HFS template.
func TestFlipFirmwareValues(t *testing.T) {
	content := loadFixture(t, fixtureHFS)

	flipped, err := FlipFirmwareValues(content, map[string]string{
		"ProcCStates": "Disabled",
		"ProcC1E":     "Disabled",
	})
	if err != nil {
		t.Fatalf("FlipFirmwareValues failed: %v", err)
	}

	if !strings.Contains(flipped, `ProcCStates: "Disabled"`) {
		t.Error("ProcCStates not flipped to Disabled")
	}

	if !strings.Contains(flipped, `ProcC1E: "Disabled"`) {
		t.Error("ProcC1E not flipped to Disabled")
	}

	if strings.Contains(flipped, `"Enabled"`) {
		t.Error("no Enabled value may remain after flipping both payload keys")
	}

	// Flipping back must restore the original content.
	back, err := FlipFirmwareValues(flipped, map[string]string{
		"ProcCStates": "Enabled",
		"ProcC1E":     "Enabled",
	})
	if err != nil {
		t.Fatalf("FlipFirmwareValues (revert) failed: %v", err)
	}

	if back != content {
		t.Error("values flip is not an exact round trip")
	}
}

// TestFlipFirmwareValuesUnknownKey verifies the failure on an unknown setting.
func TestFlipFirmwareValuesUnknownKey(t *testing.T) {
	content := loadFixture(t, fixtureHFS)

	if _, err := FlipFirmwareValues(content, map[string]string{"ThisSettingDoesNotExist": "Enabled"}); err == nil {
		t.Fatal("expected an error for an unknown firmware setting")
	}
}

// TestRedfishHostFromWorkerBlock verifies the BMC host parsing.
func TestRedfishHostFromWorkerBlock(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	block, err := ExtractWorkerBlock(content, testWorkerHostname)
	if err != nil {
		t.Fatalf("ExtractWorkerBlock failed: %v", err)
	}

	host, err := RedfishHostFromWorkerBlock(block.Text)
	if err != nil {
		t.Fatalf("RedfishHostFromWorkerBlock failed: %v", err)
	}

	if host != "192.168.34.241" {
		t.Errorf("parsed BMC host = %q, want 192.168.34.241", host)
	}
}

// TestImageSetFromClusterInstance verifies the imageSet reference parsing.
func TestImageSetFromClusterInstance(t *testing.T) {
	content := loadFixture(t, fixtureCI)

	imageSet, err := ImageSetFromClusterInstance(content)
	if err != nil {
		t.Fatalf("ImageSetFromClusterInstance failed: %v", err)
	}

	if imageSet != "img4.22.22-x86-64-appsub" {
		t.Errorf("imageSet = %q, want img4.22.22-x86-64-appsub", imageSet)
	}

	if _, err := ImageSetFromClusterInstance("kind: ConfigMap\n"); err == nil {
		t.Error("expected an error for a non-ClusterInstance document")
	}
}

// TestImageSetVersion verifies the version extraction out of imageSet names.
func TestImageSetVersion(t *testing.T) {
	for name, want := range map[string]string{
		"img4.22.22-x86-64-appsub":                     "4.22.22",
		"img5.0.1-x86-64-appsub":                       "5.0.1",
		"img4.22.0-0.nightly-2026-10-27-151330-x86-64": "4.22.0",
	} {
		got, err := ImageSetVersion(name)
		if err != nil || got != want {
			t.Errorf("ImageSetVersion(%q) = %q, %v; want %q", name, got, err, want)
		}
	}

	if _, err := ImageSetVersion("4.22.22"); err == nil {
		t.Error("expected an error for a name without the img prefix")
	}
}

// TestMajorMinor verifies the major.minor reduction.
func TestMajorMinor(t *testing.T) {
	for version, want := range map[string]string{
		"4.22.22": "4.22",
		"5.0.1":   "5.0",
		"5.0":     "5.0",
	} {
		got, err := MajorMinor(version)
		if err != nil || got != want {
			t.Errorf("MajorMinor(%q) = %q, %v; want %q", version, got, err, want)
		}
	}

	if _, err := MajorMinor("5"); err == nil {
		t.Error("expected an error for a version without a minor part")
	}
}
