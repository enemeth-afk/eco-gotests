// Package scalecycle implements the worker scale-in/scale-out cycle mechanics of the
// ZTP firmware scenarios, following the officially documented flow
// (ztp-deleting-node-using-siteconfig.adoc) plus the required live interventions
// observed during the CNF-24975 manual campaign:
//
//   - the BMAC Agent cleanup verification (the docs promise the Agent is deleted
//     automatically when the annotated BMH is pruned; the manual agent deletion is
//     kept only as a timed fallback)
//   - the BMH inspection-skip annotate race (poll the freshly created BMH at short
//     intervals and annotate inspect.metal3.io=disabled before BMO starts inspection)
//   - the stuck PreprovisioningImage finalizer left behind by the scale-in
//   - the per-node InfraEnv cleanup
package scalecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/assisted"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// typesJSONPatch is the JSON patch content type used for the PPI finalizer removal.
const typesJSONPatch = types.JSONPatchType

// ppiGVR is the GroupVersionResource of the PreprovisioningImage CRD.
var ppiGVR = schema.GroupVersionResource{
	Group:    "metal3.io",
	Version:  "v1alpha1",
	Resource: "preprovisioningimages",
}

// WaitForBMHDeleted waits until the BMH object is gone from the hub.
func WaitForBMHDeleted(
	apiClient *clients.Settings, name, nsname string, timeout time.Duration,
) error {
	if err := apiClient.AttachScheme(bmhv1alpha1.AddToScheme); err != nil {
		return fmt.Errorf("register BareMetalHost API: %w", err)
	}

	return waitForBMHDeleted(apiClient.Client, client.ObjectKey{Namespace: nsname, Name: name}, timeout)
}

func waitForBMHDeleted(apiClient client.Reader, key client.ObjectKey, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(context.Background(), tsparams.BMHAppearPollInterval, timeout, true,
		func(ctx context.Context) (bool, error) {
			// bmh.Pull uses Exists and does not preserve the underlying read error.
			err := apiClient.Get(ctx, key, &bmhv1alpha1.BareMetalHost{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}

			return false, err
		})
	if err != nil {
		return fmt.Errorf("could not confirm deletion of BMH %s: %w", key, err)
	}

	return nil
}

// WaitForBMHAndAnnotateInspectionSkip polls for the freshly created BMH at short
// intervals and, the moment it appears, annotates inspect.metal3.io=disabled to win the
// race against BMO's 30-minute inspection. The SiteConfig-rendered annotation value is
// observed to arrive empty on the fresh BMH, so the direct annotate is mandatory.
func WaitForBMHAndAnnotateInspectionSkip(
	apiClient *clients.Settings, name, nsname string, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		bmhBuilder, err := bmh.Pull(apiClient, name, nsname)
		if err == nil && bmhBuilder.Exists() {
			if value, ok := bmhBuilder.Definition.Annotations[tsparams.InspectSkipAnnotation]; ok &&
				value == tsparams.InspectSkipAnnotationValue {
				klog.V(4).Infof("BMH %s/%s already carries the inspection skip annotation", nsname, name)

				return nil
			}

			return annotateBMH(apiClient, name, nsname)
		}

		time.Sleep(tsparams.BMHAppearPollInterval)
	}

	return fmt.Errorf("BMH %s/%s did not appear within %s", nsname, name, timeout)
}

// annotateBMH sets the inspection skip annotation on the BMH via the runtime client.
func annotateBMH(apiClient *clients.Settings, name, nsname string) error {
	ctx := context.TODO()

	host := &bmhv1alpha1.BareMetalHost{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: nsname},
	}

	if err := apiClient.Get(ctx, client.ObjectKey{Name: name, Namespace: nsname}, host); err != nil {
		return fmt.Errorf("failed to get BMH %s/%s for annotation: %w", nsname, name, err)
	}

	if host.Annotations == nil {
		host.Annotations = map[string]string{}
	}

	host.Annotations[tsparams.InspectSkipAnnotation] = tsparams.InspectSkipAnnotationValue

	if err := apiClient.Update(ctx, host); err != nil {
		return fmt.Errorf("failed to annotate BMH %s/%s: %w", nsname, name, err)
	}

	klog.V(4).Infof("annotated BMH %s/%s with %s=%s",
		nsname, name, tsparams.InspectSkipAnnotation, tsparams.InspectSkipAnnotationValue)

	return nil
}

// ErrAgentStillPresent means a successful read found an Agent until the wait expired.
var ErrAgentStillPresent = errors.New("worker Agent still present")

// WaitForAgentDeleted polls until no Agent CR labeled with the worker's BMH remains on
// the hub. With the documented scale-in sequence (annotate -> verify on the live BMH ->
// prune) BMAC deletes the Agent automatically once the annotated BMH is deleted - this
// wait verifies exactly the docs' promise. Callers fall back to DeleteAgentByBMHLabel
// when it times out (and should log that BMAC did not fire).
func WaitForAgentDeleted(
	apiClient *clients.Settings, bmhName, nsname string, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for {
		agents, err := assisted.ListAgents(apiClient,
			client.InNamespace(nsname),
			client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
		if err != nil {
			return fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
		}

		if len(agents) == 0 {
			klog.V(4).Infof("no agent labeled with BMH %s/%s remains (BMAC cleanup verified)",
				nsname, bmhName)

			return nil
		}

		if len(agents) != 1 {
			return fmt.Errorf("expected at most one Agent for BMH %s/%s, found %d", nsname, bmhName, len(agents))
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%w for BMH %s/%s after %s", ErrAgentStillPresent, nsname, bmhName, timeout)
		}

		time.Sleep(min(remaining, tsparams.BMHAppearPollInterval))
	}
}

// DeleteAgentByBMHLabel finds the leftover Agent CR bound to the worker's BMH (by the
// agent-install.openshift.io/bmh label) and deletes it. This single deletion cascades
// machine -> node -> spoke-side BMH cleanup within about a minute.
//
// NOTE: with the documented scale-in sequence this is only a FALLBACK - BMAC is
// expected to delete the Agent by itself (see WaitForAgentDeleted). It stays for the
// case where BMAC does not fire, so the scenario still converges.
func DeleteAgentByBMHLabel(apiClient *clients.Settings, bmhName, nsname string) error {
	agents, err := assisted.ListAgents(apiClient,
		client.InNamespace(nsname),
		client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
	if err != nil {
		return fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
	}

	if len(agents) == 0 {
		klog.V(4).Infof("no agent labeled with BMH %s/%s (nothing to delete)", nsname, bmhName)

		return nil
	}

	if len(agents) != 1 {
		return fmt.Errorf("refusing to delete any of %d Agents for BMH %s/%s", len(agents), nsname, bmhName)
	}

	agent := agents[0].Definition
	if agent.Labels[tsparams.AgentBMHLabel] != bmhName || agent.Namespace != nsname || agent.UID == "" || agent.ResourceVersion == "" {
		return fmt.Errorf("could not verify Agent %s as the current Agent for BMH %s/%s", agent.Name, nsname, bmhName)
	}

	klog.V(4).Infof("deleting leftover agent %s (BMH %s)", agent.Name, bmhName)
	if err := apiClient.Delete(context.Background(), agent, client.Preconditions{
		UID: &agent.UID, ResourceVersion: &agent.ResourceVersion,
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete agent %s: %w", agent.Name, err)
	}

	return nil
}

// DeleteInfraEnv deletes the per-node InfraEnv left behind by the scale-in (the known
// SiteConfig prune gap). A missing InfraEnv is not an error.
func DeleteInfraEnv(apiClient *clients.Settings, name, nsname string) error {
	infraEnvs, err := assisted.ListInfraEnvs(apiClient, nsname)
	if err != nil {
		return fmt.Errorf("failed to list InfraEnvs in %s: %w", nsname, err)
	}

	for _, infraEnv := range infraEnvs {
		if infraEnv.Definition.Name != name {
			continue
		}

		klog.V(4).Infof("deleting lingering InfraEnv %s/%s", nsname, name)

		if err := infraEnv.Delete(); err != nil {
			return fmt.Errorf("failed to delete InfraEnv %s/%s: %w", nsname, name, err)
		}

		return nil
	}

	klog.V(4).Infof("InfraEnv %s/%s not found (nothing to delete)", nsname, name)

	return nil
}

// FixStuckPreprovisioningImage removes the finalizer of a PreprovisioningImage stuck in
// Deleting since the scale-in. The scale-out BMH blocks in preparing while the stale PPI
// hangs ("PreprovisioningImage is being deleted, waiting for new one"), so the
// finalizer must be force-removed; BMO then creates a fresh PPI. A healthy or absent
// PPI is a no-op.
func FixStuckPreprovisioningImage(apiClient *clients.Settings, name, nsname string) error {
	ctx := context.TODO()

	obj, err := apiClient.Resource(ppiGVR).Namespace(nsname).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		klog.V(4).Infof("PreprovisioningImage %s/%s not found (nothing to fix): %v", nsname, name, err)

		return nil
	}

	if obj.GetDeletionTimestamp().IsZero() {
		klog.V(4).Infof("PreprovisioningImage %s/%s is not being deleted (nothing to fix)", nsname, name)

		return nil
	}

	if len(obj.GetFinalizers()) == 0 {
		klog.V(4).Infof("PreprovisioningImage %s/%s has no finalizers (nothing to fix)", nsname, name)

		return nil
	}

	klog.V(4).Infof("force-removing finalizers of stuck PreprovisioningImage %s/%s", nsname, name)

	patch, err := json.Marshal([]map[string]interface{}{
		{"op": "remove", "path": "/metadata/finalizers"},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal the PPI finalizer patch: %w", err)
	}

	_, err = apiClient.Resource(ppiGVR).Namespace(nsname).
		Patch(ctx, name, typesJSONPatch, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("failed to patch the stuck PreprovisioningImage %s/%s: %w", nsname, name, err)
	}

	return nil
}
