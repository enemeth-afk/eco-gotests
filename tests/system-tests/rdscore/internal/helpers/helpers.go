// Package helpers provides the shared query and wait logic of the ZTP firmware
// scenarios: HostFirmwareSettings state, BMC credentials from the hub secret, and the
// node-join wait loop with symptom-driven RE-IMAGE finishing.
package helpers

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	conditionsv1 "github.com/openshift/custom-resource-status/conditions/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/assisted"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusteroperator"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/finishing"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetHFS returns the live HostFirmwareSettings object of the worker.
func GetHFS(apiClient *clients.Settings, name, nsname string) (*bmhv1alpha1.HostFirmwareSettings, error) {
	hfs, err := bmh.PullHFS(apiClient, name, nsname)
	if err != nil {
		return nil, fmt.Errorf("failed to pull HFS %s/%s: %w", nsname, name, err)
	}

	hfsObject, err := hfs.Get()
	if err != nil {
		return nil, fmt.Errorf("failed to get HFS %s/%s: %w", nsname, name, err)
	}

	return hfsObject, nil
}

// HFSCondition returns the status of the given HFS status condition ("" when absent).
func HFSCondition(hfs *bmhv1alpha1.HostFirmwareSettings, conditionType string) string {
	for _, condition := range hfs.Status.Conditions {
		if condition.Type == conditionType {
			return string(condition.Status)
		}
	}

	return ""
}

// WaitHFSCondition polls the HFS until the given condition reaches the wanted status.
func WaitHFSCondition(
	apiClient *clients.Settings, name, nsname, conditionType, wanted string, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		hfs, err := GetHFS(apiClient, name, nsname)
		if err == nil {
			if value := HFSCondition(hfs, conditionType); value == wanted {
				klog.V(4).Infof("HFS %s/%s condition %s=%s", nsname, name, conditionType, wanted)

				return nil
			}

			klog.V(4).Infof("waiting for HFS %s condition %s=%s (currently %q)",
				name, conditionType, wanted, HFSCondition(hfs, conditionType))
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("HFS %s/%s condition %s did not reach %s within %s",
		nsname, name, conditionType, wanted, timeout)
}

// GetSpokeBMCredentials reads the BMC (Redfish) credentials of the worker from the hub
// secret referenced by its ClusterInstance node block.
func GetSpokeBMCredentials(apiClient *clients.Settings, secretName, nsname string) (string, string, error) {
	ctx := context.TODO()

	secret, err := apiClient.Secrets(nsname).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("failed to get BMC secret %s/%s: %w", nsname, secretName, err)
	}

	username, ok := secret.Data["username"]
	if !ok {
		return "", "", fmt.Errorf("BMC secret %s/%s has no username key", nsname, secretName)
	}

	password, ok := secret.Data["password"]
	if !ok {
		return "", "", fmt.Errorf("BMC secret %s/%s has no password key", nsname, secretName)
	}

	return string(username), string(password), nil
}

// NodeExists reports whether the node object exists on the cluster.
func NodeExists(apiClient *clients.Settings, nodeName string) bool {
	node, err := nodes.Pull(apiClient, nodeName)

	return err == nil && node.Exists()
}

// WaitForNodeJoin waits for the scale-out to fully complete: the BMH provisioned, the
// worker's agent reporting Installed, and the node Ready on the spoke. The RE-IMAGE
// finishing fixes are applied on symptom detection while waiting:
//
//   - verified worker CSRs still pending 2 minutes after the node object appeared get approved
//     iteratively (the fresh install's kubelet cannot bootstrap its certificates without
//     the approval; the node object itself may exist and even look Ready earlier because
//     the OLD OS - still on disk - re-registers it first, the "inverted join ordering";
//     that early Ready is NOT a join and is ignored by this gate)
//   - a NotReady node carrying stale OVN annotations gets the nine annotations removed
//     and its ovnkube-node pod force-deleted
//   - a node missing the MCD currentConfig/desiredConfig annotations gets them set from
//     the worker pool's rendered configuration
func WaitForNodeJoin(
	hubClient, spokeClient *clients.Settings,
	bmhName, nodeName, nsname string,
	workerIPs []netip.Addr,
	timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	nodeSeen := time.Time{}

	bmhProvisioned := false

	for time.Now().Before(deadline) {
		if !bmhProvisioned {
			bmhBuilder, err := bmh.Pull(hubClient, bmhName, nsname)
			if err == nil && bmhBuilder.Exists() {
				state := string(bmhBuilder.Definition.Status.Provisioning.State)

				if state == tsparams.BMHProvisionedState || state == tsparams.BMHDetachedState {
					bmhProvisioned = true
					klog.V(4).Infof("BMH %s/%s is %s", nsname, bmhName, state)
				} else {
					klog.V(4).Infof("waiting for BMH %s (state %s)", bmhName, state)
				}
			}
		}

		if NodeExists(spokeClient, nodeName) {
			if nodeSeen.IsZero() {
				nodeSeen = time.Now()
				klog.V(4).Infof("node %s appeared; waiting for the full join", nodeName)
			}

			// CSR approval: only after the node has existed for a couple of minutes, so
			// that auto-approved (REJOIN) CSRs are not touched.
			if time.Since(nodeSeen) > tsparams.CSRAppearDelay {
				if err := finishing.ApprovePendingCSRs(spokeClient, nodeName, workerIPs, time.Minute); err != nil {
					klog.V(4).Infof("CSR approval pass failed (will retry): %v", err)
				}
			}

			ready, err := nodeIsReady(spokeClient, nodeName)
			if err != nil {
				return err
			}

			// OVN stale annotations: the ovnkube crash-loop keeps the node NotReady.
			if !ready {
				if stale, err := finishing.NodeHasStaleOVNAnnotations(spokeClient, nodeName); err == nil && stale {
					klog.V(4).Infof("node %s is NotReady with stale OVN annotations; clearing them", nodeName)

					if err := finishing.ClearOVNAnnotationsAndRestartOvn(spokeClient, nodeName); err != nil {
						klog.V(4).Infof("OVN annotation cleanup failed (will retry): %v", err)
					}
				}
			}

			// MCD bootstrap: set the config annotations so the daemon leaves bootstrap mode.
			if err := finishing.FixMCDBootstrapAnnotations(spokeClient, nodeName); err != nil {
				klog.V(4).Infof("MCD annotation fix not applicable yet: %v", err)
			}

			agentDone := false

			if agentDone, err = agentInstalledForBMH(hubClient, bmhName, nsname); err != nil {
				klog.V(4).Infof("could not check the worker agent yet: %v", err)
			}

			if bmhProvisioned && agentDone && ready {
				klog.V(4).Infof("worker %s fully joined (BMH provisioned, agent installed, node Ready)",
					nodeName)

				return nil
			}
		}

		time.Sleep(30 * time.Second)
	}

	return fmt.Errorf("worker %s did not fully join within %s", nodeName, timeout)
}

// agentInstalledForBMH reports whether the agent bound to the given BMH carries the
// Installed condition.
func agentInstalledForBMH(apiClient *clients.Settings, bmhName, nsname string) (bool, error) {
	agents, err := assisted.ListAgents(apiClient,
		client.InNamespace(nsname),
		client.MatchingLabels{tsparams.AgentBMHLabel: bmhName})
	if err != nil {
		return false, fmt.Errorf("failed to list agents labeled with BMH %s: %w", bmhName, err)
	}

	for _, agent := range agents {
		agentObject, err := agent.Get()
		if err != nil {
			continue
		}

		for _, condition := range agentObject.Status.Conditions {
			if string(condition.Type) == "Installed" && string(condition.Status) == "True" {
				return true, nil
			}
		}
	}

	return false, nil
}

// nodeIsReady returns the node's Ready condition value.
func nodeIsReady(apiClient *clients.Settings, nodeName string) (bool, error) {
	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return false, fmt.Errorf("failed to pull node %s: %w", nodeName, err)
	}

	for _, condition := range node.Definition.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue, nil
		}
	}

	return false, nil
}

// WaitForNumberOfReadyNodes waits until exactly the given number of nodes report Ready.
// Unlike a plain node-object count, this is immune to the lab's enforce-mode
// gateway-label policy re-creating a bare NotReady node object after the documented
// scale-in deleted it (the phantom carries "Kubelet never posted node status").
func WaitForNumberOfReadyNodes(apiClient *clients.Settings, expected int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		nodeList, err := nodes.List(apiClient)
		if err != nil {
			return fmt.Errorf("failed to list nodes: %w", err)
		}

		ready := 0

		for _, node := range nodeList {
			for _, condition := range node.Definition.Status.Conditions {
				if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
					ready++

					break
				}
			}
		}

		if ready == expected {
			klog.V(4).Infof("%d nodes are Ready", ready)

			return nil
		}

		klog.V(4).Infof("waiting for %d Ready nodes, currently %d (of %d objects)",
			expected, ready, len(nodeList))

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("did not reach %d Ready nodes within %s", expected, timeout)
}

// WaitForCrioMetricsPod waits until the crio metrics pod of the worker node runs (the
// regression check for a fully finished join).
func WaitForCrioMetricsPod(apiClient *clients.Settings, nodeName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	ctx := context.TODO()

	podName := tsparams.CrioMetricsPodPrefix + nodeName

	for time.Now().Before(deadline) {
		pod, err := apiClient.Pods(tsparams.CrioMetricsPodNamespace).Get(ctx, podName, metav1.GetOptions{})
		if err == nil && pod.Status.Phase == corev1.PodRunning {
			klog.V(4).Infof("crio metrics pod %s is Running", podName)

			return nil
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("crio metrics pod %s did not reach Running within %s", podName, timeout)
}

// AgentInstalledCount returns the count of agents in the namespace whose Installed
// condition is true (the oc table's "Done" stage).
func AgentInstalledCount(apiClient *clients.Settings, nsname string) (int, error) {
	agents, err := assisted.ListAgents(apiClient, client.InNamespace(nsname))
	if err != nil {
		return 0, fmt.Errorf("failed to list agents in %s: %w", nsname, err)
	}

	installed := 0

	for _, agent := range agents {
		agentObject, err := agent.Get()
		if err != nil {
			return 0, fmt.Errorf("failed to get agent %s: %w", agent.Definition.Name, err)
		}

		if conditionIsTrue(agentObject.Status.Conditions, "Installed") {
			installed++
		}
	}

	return installed, nil
}

// conditionIsTrue reports whether the condition list carries the type with status True.
func conditionIsTrue(conditions []conditionsv1.Condition, conditionType string) bool {
	for _, condition := range conditions {
		if string(condition.Type) == conditionType && string(condition.Status) == "True" {
			return true
		}
	}

	return false
}

// NoPendingCSRs returns an error when the cluster still has pending CSRs.
func NoPendingCSRs(apiClient *clients.Settings) error {
	ctx := context.TODO()

	csrList, err := apiClient.K8sClient.CertificatesV1().CertificateSigningRequests().
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list CSRs: %w", err)
	}

	for _, csr := range csrList.Items {
		approved := false

		for _, condition := range csr.Status.Conditions {
			if condition.Type == certificatesv1.CertificateApproved && string(condition.Status) == "True" {
				approved = true
			}
		}

		if !approved {
			return fmt.Errorf("CSR %s is still pending", csr.Name)
		}
	}

	return nil
}

// ClusterOperatorsHealthy returns an error when any spoke cluster operator is not
// Available or is Degraded. The known single-worker noise (monitoring, ingress) is only
// tolerated while the cluster is in steady state B; in steady state A it is a failure.
func ClusterOperatorsHealthy(apiClient *clients.Settings) error {
	ctx := context.TODO()

	coList, err := apiClient.ClusterOperators().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list cluster operators: %w", err)
	}

	for i := range coList.Items {
		co := &coList.Items[i]

		builder, err := clusteroperator.Pull(apiClient, co.Name)
		if err != nil {
			return fmt.Errorf("failed to pull cluster operator %s: %w", co.Name, err)
		}

		if !builder.IsAvailable() {
			return fmt.Errorf("cluster operator %s is not Available", co.Name)
		}

		if builder.IsDegraded() {
			return fmt.Errorf("cluster operator %s is Degraded", co.Name)
		}
	}

	return nil
}

// WaitAgentsInstalled waits until the expected number of agents reports Installed.
func WaitAgentsInstalled(
	apiClient *clients.Settings, nsname string, expected int, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	count := -1

	for time.Now().Before(deadline) {
		var err error

		count, err = AgentInstalledCount(apiClient, nsname)
		if err == nil && count == expected {
			return nil
		}

		time.Sleep(15 * time.Second)
	}

	return fmt.Errorf("%d/%d agents did not report Installed within %s", count, expected, timeout)
}

// AreClustersPresent reports whether all provided clients are initialized.
func AreClustersPresent(clients ...*clients.Settings) bool {
	for _, cluster := range clients {
		if cluster == nil {
			return false
		}
	}

	return true
}

// WaitForNumberOfNodes waits until the cluster reports the expected number of nodes.
func WaitForNumberOfNodes(
	apiClient *clients.Settings, expected int, timeout time.Duration,
) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		nodeList, err := nodes.List(apiClient)
		if err == nil && len(nodeList) == expected {
			return nil
		}

		time.Sleep(5 * time.Second)
	}

	return fmt.Errorf("cluster did not report %d nodes within %s", expected, timeout)
}

// IsClusterStable reports whether the cluster has no unschedulable nodes.
func IsClusterStable(apiClient *clients.Settings) (bool, error) {
	nodeList, err := nodes.List(apiClient)
	if err != nil {
		return false, err
	}

	for _, node := range nodeList {
		if node.Definition.Spec.Unschedulable {
			return false, nil
		}
	}

	return true, nil
}
