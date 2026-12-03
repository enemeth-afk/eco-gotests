// Package biosverify provides out-of-band verification of the scale-out worker's BIOS
// settings via Redfish (iDRAC), independent of Kubernetes. It reads the full BIOS
// attribute set (471 attributes on the Dell R750 test host) and diffs it against the
// campaign baseline captured on 2026-11-04 (testdata/bmc-baseline.json).
package biosverify

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/stmcginnis/gofish"
)

//go:embed testdata/bmc-baseline.json
var baselineRaw []byte

// AttributeDiff describes one BIOS attribute that differs between two snapshots.
type AttributeDiff struct {
	Attribute string
	Before    string
	After     string
}

// BaselineAttributes returns the campaign baseline BIOS attributes.
func BaselineAttributes() (map[string]string, error) {
	var parsed struct {
		Attributes map[string]any `json:"Attributes"`
	}

	if err := json.Unmarshal(baselineRaw, &parsed); err != nil {
		return nil, fmt.Errorf("failed to parse the embedded BMC baseline: %w", err)
	}

	attributes := make(map[string]string, len(parsed.Attributes))

	for key, value := range parsed.Attributes {
		attributes[key] = fmt.Sprintf("%v", value)
	}

	return attributes, nil
}

// GetBiosAttributes reads the full BIOS attribute set of the host behind the given
// BMC address, using the given Redfish credentials.
func GetBiosAttributes(bmcHost, username, password string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	client, err := gofish.ConnectContext(ctx, gofish.ClientConfig{
		Endpoint: "https://" + bmcHost,
		Username: username,
		Password: password,
		Insecure: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the Redfish endpoint %s: %w", bmcHost, err)
	}

	defer func() {
		client.Logout()
	}()

	systems, err := client.Service.Systems()
	if err != nil {
		return nil, fmt.Errorf("failed to list Redfish systems on %s: %w", bmcHost, err)
	}

	if len(systems) == 0 {
		return nil, fmt.Errorf("no Redfish systems found on %s", bmcHost)
	}

	bios, err := systems[0].Bios()
	if err != nil {
		return nil, fmt.Errorf("failed to read the Bios resource on %s: %w", bmcHost, err)
	}

	attributes := make(map[string]string, len(bios.Attributes))

	for key, value := range bios.Attributes {
		attributes[key] = fmt.Sprintf("%v", value)
	}

	return attributes, nil
}

// DiffAttributes returns the sorted list of attributes that differ between the two
// snapshots (missing attributes count as differing with an empty side).
func DiffAttributes(before, after map[string]string) []AttributeDiff {
	keys := make(map[string]struct{})

	for key := range before {
		keys[key] = struct{}{}
	}

	for key := range after {
		keys[key] = struct{}{}
	}

	var diffs []AttributeDiff

	for key := range keys {
		if before[key] != after[key] {
			diffs = append(diffs, AttributeDiff{
				Attribute: key,
				Before:    before[key],
				After:     after[key],
			})
		}
	}

	sort.Slice(diffs, func(i, j int) bool {
		return diffs[i].Attribute < diffs[j].Attribute
	})

	return diffs
}

// BookkeepingAttributes are BIOS attributes the install/reboot flow of this lab touches
// by design: one-time-boot device pointers that index the boot sequence and drift with
// every vmedia installation (RAID.SL.3-2 -> RAID.SL.3-3 after a reinstall). The manual
// campaign observed the same pair ("2 one-time-boot bookkeeping attributes") and showed
// they do not affect the firmware settings under test. They are excluded from the
// steady-state baseline comparison.
var BookkeepingAttributes = []string{
	"OneTimeUefiBootSeqDev",
	"SetBootOrderEn",
}

// FilterDiffs drops the given attributes from the diff list (returns the input when
// nothing is ignored).
func FilterDiffs(diffs []AttributeDiff, ignored []string) []AttributeDiff {
	ignoreSet := make(map[string]struct{}, len(ignored))

	for _, attribute := range ignored {
		ignoreSet[attribute] = struct{}{}
	}

	filtered := make([]AttributeDiff, 0, len(diffs))

	for _, diff := range diffs {
		if _, ok := ignoreSet[diff.Attribute]; ok {
			continue
		}

		filtered = append(filtered, diff)
	}

	return filtered
}

// FormatDiffs renders a diff list for logs.
func FormatDiffs(diffs []AttributeDiff) string {
	if len(diffs) == 0 {
		return "no differing attributes"
	}

	lines := make([]string, 0, len(diffs))
	for _, diff := range diffs {
		lines = append(lines, fmt.Sprintf("  %s: %q -> %q", diff.Attribute, diff.Before, diff.After))
	}

	return fmt.Sprintf("%d differing attributes:\n%s", len(diffs), strings.Join(lines, "\n"))
}
