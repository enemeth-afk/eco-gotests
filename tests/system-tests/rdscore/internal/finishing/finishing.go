// Package finishing implements the RE-IMAGE finishing fixes a re-installed worker node
// needs in this lab before it can join the spoke cluster. All fixes are applied on
// symptom detection, not blindly:
//
//   - kubelet CSRs stay pending (the cluster-machine-approver has no Machine linkage at
//     join time) -> approve client+serving CSRs iteratively
//   - ovnkube-controller crash-loops on stale OVN annotations of the bare node object
//     the old OS registered -> remove the nine k8s.ovn.org/* annotations and delete the
//     node's ovnkube-node pod
//   - the MachineConfigDaemon stays in bootstrap mode (missing desiredConfig annotation)
//     -> set currentConfig/desiredConfig from the worker pool's rendered config
package finishing

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/mco"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/nodes"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ApprovePendingCSRs approves only validated kubelet requests for the target worker.
func ApprovePendingCSRs(apiClient *clients.Settings, worker string, ips []netip.Addr, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			return approveWorkerCSRs(ctx, apiClient, worker, ips)
		})
	if err != nil {
		return fmt.Errorf("waiting for worker %s CSR approvals: %w", worker, err)
	}

	return nil
}

// approveWorkerCSRs performs a single approval pass and reports whether no work remained.
func approveWorkerCSRs(ctx context.Context, apiClient *clients.Settings, worker string, ips []netip.Addr) (bool, error) {
	csrList, err := apiClient.K8sClient.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list CSRs: %w", err)
	}

	done := true

	for _, csr := range csrList.Items {
		if !isWorkerCSR(csr, worker, ips) {
			continue
		}

		done = false
		if err := approveCSR(ctx, apiClient, csr); err != nil {
			klog.V(4).Infof("approving CSR %s failed (will retry): %v", csr.Name, err)
		}
	}

	return done, nil
}

const nodeBootstrapper = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"

func isWorkerCSR(csr certificatesv1.CertificateSigningRequest, worker string, ips []netip.Addr) bool {
	if worker == "" || csr.DeletionTimestamp != nil || len(csr.Status.Conditions) != 0 || len(csr.Status.Certificate) != 0 {
		return false
	}

	block, rest := pem.Decode(csr.Spec.Request)
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(rest) != 0 {
		return false
	}

	request, err := x509.ParseCertificateRequest(block.Bytes)
	identity := "system:node:" + worker
	if err != nil || request.CheckSignature() != nil || request.Subject.CommonName != identity ||
		!slices.Equal(request.Subject.Organization, []string{"system:nodes"}) ||
		len(request.EmailAddresses) != 0 || len(request.URIs) != 0 {
		return false
	}

	switch csr.Spec.SignerName {
	case certificatesv1.KubeAPIServerClientKubeletSignerName:
		// The initial client request uses the OCP MCO bootstrap service account.
		// Client rotation (if requested) must come from the worker's node identity.
		requesterOK := (csr.Spec.Username == nodeBootstrapper &&
			slices.Contains(csr.Spec.Groups, "system:serviceaccounts:openshift-machine-config-operator")) ||
			(csr.Spec.Username == identity && slices.Contains(csr.Spec.Groups, "system:nodes"))

		return requesterOK && kubeletUsages(csr.Spec.Usages, certificatesv1.UsageClientAuth) &&
			len(request.DNSNames) == 0 && len(request.IPAddresses) == 0
	case certificatesv1.KubeletServingSignerName:
		if csr.Spec.Username != identity || !slices.Contains(csr.Spec.Groups, "system:nodes") ||
			!kubeletUsages(csr.Spec.Usages, certificatesv1.UsageServerAuth) ||
			len(request.DNSNames)+len(request.IPAddresses) == 0 {
			return false
		}

		for _, name := range request.DNSNames {
			if name != worker {
				return false
			}
		}

		for _, rawIP := range request.IPAddresses {
			ip, ok := netip.AddrFromSlice(rawIP)
			if !ok || !slices.Contains(ips, ip.Unmap()) {
				return false
			}
		}

		return true
	default:
		return false
	}
}

func kubeletUsages(usages []certificatesv1.KeyUsage, auth certificatesv1.KeyUsage) bool {
	return slices.Contains(usages, auth) && slices.Contains(usages, certificatesv1.UsageDigitalSignature) &&
		(len(usages) == 2 || (len(usages) == 3 && slices.Contains(usages, certificatesv1.UsageKeyEncipherment)))
}

// approveCSR adds the Approved condition to the CSR.
func approveCSR(ctx context.Context, apiClient *clients.Settings, csr certificatesv1.CertificateSigningRequest) error {
	klog.V(4).Infof("approving CSR %s", csr.Name)

	csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type:           certificatesv1.CertificateApproved,
		Status:         "True",
		Reason:         "EcoGotestsNodeAdd",
		Message:        "approved by eco-gotests node finishing",
		LastUpdateTime: metav1.Now(),
	})

	// The Approved condition may only be added through the /approval subresource;
	// a status update is rejected with "updates may not add a condition of type
	// Approved" (observed live). This mirrors what `oc adm certificate approve` does.
	_, err := apiClient.K8sClient.CertificatesV1().CertificateSigningRequests().
		UpdateApproval(ctx, csr.Name, &csr, metav1.UpdateOptions{})

	return err
}

// NodeHasStaleOVNAnnotations reports whether the node object still carries any of the
// nine OVN annotations (symptom detection for the ovnkube crash-loop fix).
func NodeHasStaleOVNAnnotations(apiClient *clients.Settings, nodeName string) (bool, error) {
	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return false, fmt.Errorf("failed to pull node %s: %w", nodeName, err)
	}

	for _, key := range tsparams.OVNNodeAnnotationKeys {
		if _, ok := node.Definition.Annotations[key]; ok {
			return true, nil
		}
	}

	return false, nil
}

// ClearOVNAnnotationsAndRestartOvn removes the nine stale OVN annotations from the node
// object and deletes the node's ovnkube-node pod. The node turns Ready within ~2 minutes.
func ClearOVNAnnotationsAndRestartOvn(apiClient *clients.Settings, nodeName string) error {
	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return fmt.Errorf("failed to pull node %s: %w", nodeName, err)
	}

	ctx := context.TODO()

	updated := node.Definition.DeepCopy()

	for _, key := range tsparams.OVNNodeAnnotationKeys {
		delete(updated.Annotations, key)
	}

	if err := apiClient.Patch(ctx, updated, client.MergeFrom(node.Definition)); err != nil {
		return fmt.Errorf("failed to remove OVN annotations from node %s: %w", nodeName, err)
	}

	klog.V(4).Infof("removed %d OVN annotation keys from node %s", len(tsparams.OVNNodeAnnotationKeys), nodeName)

	return deleteOvnKubeNodePod(apiClient, nodeName)
}

// deleteOvnKubeNodePod deletes the ovnkube-node pods scheduled on the given node.
func deleteOvnKubeNodePod(apiClient *clients.Settings, nodeName string) error {
	ctx := context.TODO()

	podList, err := apiClient.Pods(tsparams.OvnKubernetesNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: tsparams.OvnKubeNodePodLabel,
	})
	if err != nil {
		return fmt.Errorf("failed to list ovnkube-node pods: %w", err)
	}

	deleted := 0

	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.Spec.NodeName != nodeName {
			continue
		}

		klog.V(4).Infof("force-deleting ovnkube-node pod %s on node %s", pod.Name, nodeName)

		// The stale pod can hang in Terminating (observed live); force-delete so the
		// daemonset places the fresh pod immediately.
		zero := int64(0)

		if err := apiClient.Pods(tsparams.OvnKubernetesNamespace).
			Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &zero}); err != nil {
			return fmt.Errorf("failed to delete ovnkube-node pod %s: %w", pod.Name, err)
		}

		deleted++
	}

	if deleted == 0 {
		klog.V(4).Infof("no ovnkube-node pod found on node %s (nothing to delete)", nodeName)
	}

	return nil
}

// FixMCDBootstrapAnnotations sets the currentConfig/desiredConfig node annotations from
// the worker MachineConfigPool's rendered configuration, pulling the MachineConfigDaemon
// out of its bootstrap mode.
func FixMCDBootstrapAnnotations(apiClient *clients.Settings, nodeName string) error {
	node, err := nodes.Pull(apiClient, nodeName)
	if err != nil {
		return fmt.Errorf("failed to pull node %s: %w", nodeName, err)
	}

	if node.Definition.Annotations[tsparams.MCDCurrentConfigAnnotation] != "" &&
		node.Definition.Annotations[tsparams.MCDDesiredConfigAnnotation] != "" {
		klog.V(4).Infof("node %s already carries MCD config annotations", nodeName)

		return nil
	}

	pool, err := mco.Pull(apiClient, tsparams.WorkerMachineConfigPoolName)
	if err != nil {
		return fmt.Errorf("failed to pull the worker MachineConfigPool: %w", err)
	}

	if pool.Definition.Status.Configuration.Name == "" {
		return fmt.Errorf("worker MachineConfigPool has no rendered configuration in its status")
	}

	renderedConfig := pool.Definition.Status.Configuration.Name

	klog.V(4).Infof("setting MCD annotations on node %s to %s", nodeName, renderedConfig)

	updated := node.Definition.DeepCopy()

	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}

	updated.Annotations[tsparams.MCDCurrentConfigAnnotation] = renderedConfig
	updated.Annotations[tsparams.MCDDesiredConfigAnnotation] = renderedConfig

	ctx := context.TODO()

	if err := apiClient.Patch(ctx, updated, client.MergeFrom(node.Definition)); err != nil {
		return fmt.Errorf("failed to set MCD annotations on node %s: %w", nodeName, err)
	}

	return nil
}
