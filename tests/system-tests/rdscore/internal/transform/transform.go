// Package transform provides assertion-guarded YAML transforms for the site-config
// repository files of the ZTP firmware scale-out scenarios. It is a Go port of the
// CNF-24975 manual campaign helper (cnf24975-edit.py): every edit anchors on unique
// substrings and fails loudly on mismatch instead of producing a corrupted file.
//
// The transforms preserve the file content verbatim (no YAML re-serialization) because
// the SiteConfig operator renders templateRefs ConfigMaps verbatim and the staged
// diff-review discipline of the manual campaign relies on exact line-level changes.
package transform

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// anchorInspectAnnotation is the BMO inspection-skip extraAnnotation carried by the
	// scale-out worker's node block.
	anchorInspectAnnotation = "        inspect.metal3.io: disabled\n"
	// removeAgentAnnotation is the BMAC cleanup annotation added by the scale-in prep.
	removeAgentAnnotation = `        bmac.agent-install.openshift.io/remove-agent-and-node-on-delete: "true"` + "\n"
	// pruneManifests is inserted at the tail of the selected node block.
	pruneManifests = "    pruneManifests:\n" +
		"    - apiVersion: metal3.io/v1alpha1\n" +
		"      kind: BareMetalHost\n"
)

type nodeBlock struct {
	name, role string
	start, end int
}

func field(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}

	var value *yaml.Node
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			if value != nil {
				return nil
			}

			value = mapping.Content[i+1]
		}
	}

	return value
}

// nodeBlocks uses YAML structure to locate actual spec.nodes entries. The text is
// edited in place, and unsupported layouts fail rather than guessing at indentation.
func nodeBlocks(content string) ([]nodeBlock, error) {
	var document, extra yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("parse ClusterInstance: %w", err)
	}

	if err := decoder.Decode(&extra); err != io.EOF || len(document.Content) != 1 {
		return nil, fmt.Errorf("expected a single ClusterInstance YAML document")
	}

	root := document.Content[0]
	kind := field(root, "kind")
	nodes := field(field(root, "spec"), "nodes")
	if kind == nil || kind.Value != "ClusterInstance" || nodes == nil || nodes.Kind != yaml.SequenceNode ||
		len(nodes.Content) == 0 {
		return nil, fmt.Errorf("expected a ClusterInstance with a nonempty spec.nodes list")
	}

	lines := strings.SplitAfter(content, "\n")
	offsets := make([]int, len(lines)+1)
	for i, line := range lines {
		offsets[i+1] = offsets[i] + len(line)
	}

	blocks := make([]nodeBlock, 0, len(nodes.Content))
	names := make(map[string]bool, len(nodes.Content))
	for _, node := range nodes.Content {
		line := node.Line - 1
		host, role := field(node, "hostName"), field(node, "role")
		if line < 0 || line >= len(lines) || node.Column != 5 || !strings.HasPrefix(lines[line], "  - ") ||
			host == nil || host.Kind != yaml.ScalarNode || host.Value == "" || names[host.Value] ||
			role == nil || role.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("unsupported or ambiguous spec.nodes entry at line %d", node.Line)
		}

		names[host.Value] = true
		blocks = append(blocks, nodeBlock{name: host.Value, role: role.Value, start: offsets[line]})
	}

	for i := range blocks {
		startLine := nodes.Content[i].Line - 1
		endLine := len(lines)
		if i+1 < len(blocks) {
			endLine = nodes.Content[i+1].Line - 1
		} else {
			for line := startLine + 1; line < len(lines); line++ {
				trimmed := strings.TrimSpace(lines[line])
				if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(lines[line], "    ") {
					endLine = line
					break
				}
			}
		}

		// Leave separator lines and comments at the next item's indentation in place.
		for endLine > startLine+1 {
			line := lines[endLine-1]
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "  #") && !strings.HasPrefix(line, "#") {
				break
			}

			endLine--
		}

		blocks[i].end = offsets[endLine]
	}

	return blocks, nil
}

func findWorkerBlock(content, workerHostname string) (nodeBlock, error) {
	blocks, err := nodeBlocks(content)
	if err != nil {
		return nodeBlock{}, err
	}

	for _, block := range blocks {
		if block.name == workerHostname && block.role == "worker" {
			return block, nil
		}
	}

	return nodeBlock{}, fmt.Errorf("worker %q not found in spec.nodes", workerHostname)
}

// WorkerBlock retains the exact node YAML and its position for scale-out.
type WorkerBlock struct {
	Text          string
	name          string
	offset        int
	remainderHash [sha256.Size]byte
}

// ExtractWorkerBlock saves the worker's node block before scale-in.
func ExtractWorkerBlock(content, workerHostname string) (WorkerBlock, error) {
	block, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return WorkerBlock{}, err
	}

	return WorkerBlock{
		Text:          content[block.start:block.end],
		name:          block.name,
		offset:        block.start,
		remainderHash: sha256.Sum256([]byte(content[:block.start] + content[block.end:])),
	}, nil
}

// PrepAnnotate implements scale-in commit A of the documented flow
// (ztp-deleting-node-using-siteconfig.adoc): it adds ONLY the BMAC
// remove-agent-and-node-on-delete annotation to the worker's node block. Nothing is
// deleted at this commit; the next step must verify the annotation on the live BMH
// before PrepPrune is committed (see ztpfw-apply.go P2).
func PrepAnnotate(content, workerHostname string) (string, error) {
	selected, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	block := content[selected.start:selected.end]
	if strings.Count(block, anchorInspectAnnotation) != 1 {
		return "", fmt.Errorf("inspect.metal3.io annotation not found exactly once in worker %s block", workerHostname)
	}

	if strings.Contains(block, "bmac.agent-install.openshift.io/remove-agent-and-node-on-delete:") {
		return "", fmt.Errorf("remove-agent annotation already present in worker %s block", workerHostname)
	}

	block = strings.Replace(block, anchorInspectAnnotation, anchorInspectAnnotation+removeAgentAnnotation, 1)

	return content[:selected.start] + block + content[selected.end:], nil
}

// PrepPrune implements scale-in commit B of the documented flow: it adds ONLY the
// node-level pruneManifests entry that makes SiteConfig skip rendering the worker BMH
// and ArgoCD delete the previously applied one. It refuses to run unless the commit-A
// remove-agent annotation is already in the worker block: the documented sequence
// (annotate -> verify on the live BMH -> prune) is what makes BMAC clean up the Agent.
func PrepPrune(content, workerHostname string) (string, error) {
	selected, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	block := content[selected.start:selected.end]

	if strings.Count(block, removeAgentAnnotation) != 1 {
		return "", fmt.Errorf(
			"commit A missing: remove-agent annotation not found exactly once in worker %s block "+
				"(documented flow requires annotate -> verify -> prune)", workerHostname)
	}

	if strings.Contains(block, "\n    pruneManifests:") {
		return "", fmt.Errorf("pruneManifests already present in worker %s block", workerHostname)
	}

	if !strings.HasSuffix(block, "\n") {
		return "", fmt.Errorf("worker %s block does not end at a line boundary", workerHostname)
	}

	return content[:selected.end] + pruneManifests + content[selected.end:], nil
}

// RemoveWorkerBlock deletes the worker's entire node block.
func RemoveWorkerBlock(content, workerHostname string) (string, error) {
	block, err := findWorkerBlock(content, workerHostname)
	if err != nil {
		return "", err
	}

	return content[:block.start] + content[block.end:], nil
}

// ReAddWorkerBlock re-inserts the saved worker node block at its original position.
func ReAddWorkerBlock(content string, savedBlock WorkerBlock, workerHostname string) (string, error) {
	if savedBlock.name != workerHostname || savedBlock.Text == "" {
		return "", fmt.Errorf("saved block does not contain hostName %s", workerHostname)
	}

	// The scale-in edits affect only this worker. A different remainder (including
	// a worker that is still present) makes its saved byte position unsafe to use.
	if sha256.Sum256([]byte(content)) != savedBlock.remainderHash {
		return "", fmt.Errorf("ClusterInstance changed outside the saved worker %s block, or worker is still present", workerHostname)
	}

	return content[:savedBlock.offset] + savedBlock.Text + content[savedBlock.offset:], nil
}

// StaticIPs returns the IP addresses declared in the worker's Git node network.
// Serving CSRs may request these addresses, never addresses learned from the CSR itself.
func (block WorkerBlock) StaticIPs() ([]netip.Addr, error) {
	type address struct{ IP string }
	type addresses struct{ Address []address }
	var entries []struct {
		NodeNetwork struct {
			Config struct {
				Interfaces []struct{ IPv4, IPv6 addresses }
			}
		} `yaml:"nodeNetwork"`
	}

	if err := yaml.Unmarshal([]byte(block.Text), &entries); err != nil {
		return nil, fmt.Errorf("parse worker network: %w", err)
	}

	if len(entries) != 1 {
		return nil, fmt.Errorf("expected one worker network entry")
	}

	var ips []netip.Addr
	for _, iface := range entries[0].NodeNetwork.Config.Interfaces {
		for _, family := range []addresses{iface.IPv4, iface.IPv6} {
			for _, entry := range family.Address {
				ip, err := netip.ParseAddr(entry.IP)
				if err != nil {
					return nil, fmt.Errorf("invalid worker network address: %w", err)
				}

				ips = append(ips, ip.Unmap())
			}
		}
	}

	return ips, nil
}

// FlipFirmwareValues sets the given BIOS attribute values in the HostFirmwareSettings
// template YAML (e.g. ProcCStates/ProcC1E to "Disabled"). Each key must already exist in
// the spec.settings block exactly once; values are replaced verbatim.
func FlipFirmwareValues(hfsContent string, values map[string]string) (string, error) {
	for key, value := range values {
		var found bool

		lines := strings.Split(hfsContent, "\n")

		for i, line := range lines {
			trimmed := strings.TrimSpace(line)

			if !strings.HasPrefix(trimmed, key+":") {
				continue
			}

			if found {
				return "", fmt.Errorf("firmware setting %s appears more than once in %s",
					key, "host-firmware-settings.yaml")
			}

			lines[i] = fmt.Sprintf("    %s: %q", key, value)
			found = true
		}

		if !found {
			return "", fmt.Errorf("firmware setting %s not found in host-firmware-settings.yaml", key)
		}

		hfsContent = strings.Join(lines, "\n")
	}

	return hfsContent, nil
}

// RedfishHostFromWorkerBlock parses the BMC host out of the worker node block's
// bmcAddress line (idrac-virtualmedia://<host>/redfish/v1/...).
func RedfishHostFromWorkerBlock(block string) (string, error) {
	const prefix = "bmcAddress: idrac-virtualmedia://"

	lines := strings.Split(block, "\n")

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}

		rest := strings.TrimPrefix(trimmed, prefix)
		host, _, found := strings.Cut(rest, "/")
		if !found || host == "" {
			return "", fmt.Errorf("cannot parse host out of bmcAddress line %q", trimmed)
		}

		return host, nil
	}

	return "", fmt.Errorf("bmcAddress line not found in worker block")
}

// ImageSetFromClusterInstance returns the spec.clusterImageSetNameRef value of the
// ClusterInstance content. The reference names the ClusterImageSet the Assisted
// Installer installs on every (re)provisioned node - the install recipe's version.
func ImageSetFromClusterInstance(content string) (string, error) {
	var document yaml.Node

	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&document); err != nil {
		return "", fmt.Errorf("parse ClusterInstance: %w", err)
	}

	if len(document.Content) != 1 {
		return "", fmt.Errorf("expected a single ClusterInstance YAML document")
	}

	root := document.Content[0]
	kind := field(root, "kind")
	imageSet := field(field(root, "spec"), "clusterImageSetNameRef")

	if kind == nil || kind.Value != "ClusterInstance" || imageSet == nil ||
		imageSet.Kind != yaml.ScalarNode || imageSet.Value == "" {
		return "", fmt.Errorf("expected spec.clusterImageSetNameRef in the ClusterInstance")
	}

	return imageSet.Value, nil
}

// ImageSetVersion extracts the OCP version out of a ClusterImageSet name
// (img4.22.22-x86-64-appsub -> 4.22.22). Nightly names truncate at the first dash
// the same way (img4.22.0-0.nightly-... -> 4.22.0).
func ImageSetVersion(imageSetName string) (string, error) {
	name, ok := strings.CutPrefix(imageSetName, "img")
	if !ok || name == "" {
		return "", fmt.Errorf("ClusterImageSet name %q does not start with img", imageSetName)
	}

	version, _, _ := strings.Cut(name, "-")
	if version == "" {
		return "", fmt.Errorf("ClusterImageSet name %q carries no version", imageSetName)
	}

	return version, nil
}

// MajorMinor reduces a version to its major.minor part (4.22.22 -> 4.22) - the level
// that must agree between the install definition and the live cluster: patch-level
// drift on a freshly installed node self-heals through the machine-config operator,
// while a major.minor drift would install an incompatible node (the in-place upgrade
// path never rewrites the hand-maintained clusterImageSetNameRef).
func MajorMinor(version string) (string, error) {
	parts := strings.Split(version, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("cannot reduce version %q to major.minor", version)
	}

	return parts[0] + "." + parts[1], nil
}
