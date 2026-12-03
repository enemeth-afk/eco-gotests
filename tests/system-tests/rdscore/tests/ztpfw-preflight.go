package rds_core_system_test

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/cluster"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/biosverify"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/helpers"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/transform"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfwinittools"
	"k8s.io/klog/v2"
)

var _ = Describe("ZTP Firmware Preflight", Label(tsparams.LabelSuite, tsparams.LabelPreflightTests), func() {
	// 24975 - Verify the steady state A baseline before any firmware scenario runs
	It("Verifies hub, spoke, git and firmware steady state before the firmware scenarios",
		reportxml.ID("24975"),
		func() {
			By("checking that the required clusters are present")

			skipUnlessClustersPresent("preflight")

			By("resolving the spoke cluster name")

			spokeName := SpokeName
			Expect(spokeName).ToNot(BeEmpty(), "spoke name could not be derived from KUBECONFIG")

			worker := ZTPFWConfig.WorkerHostname
			Expect(worker).ToNot(BeEmpty(), "ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME must be set")

			klog.V(tsparams.LogLevel).Infof("spoke %s, worker %s", spokeName, worker)

			By("checking that the ArgoCD application is synced and healthy")

			appName := ZTPFWConfig.ArgoCDApp

			revision, syncStatus, healthStatus, err := gitops.CurrentAppRevision(
				HubAPIClient, appName, tsparams.OpenshiftGitOpsNamespace)
			Expect(err).ToNot(HaveOccurred(), "failed to read the ArgoCD application state")

			Expect(syncStatus).To(Equal("Synced"), "ArgoCD application %s is not Synced", appName)
			Expect(healthStatus).To(Equal("Healthy"), "ArgoCD application %s is not Healthy", appName)

			By("cloning the site-config repository and comparing HEAD with the synced revision")

			siteRepo, err := gitops.CloneSiteRepo(
				HubAPIClient, appName, tsparams.OpenshiftGitOpsNamespace, spokeName,
				GinkgoT().TempDir(), "", "", "", "")
			Expect(err).ToNot(HaveOccurred(), "failed to clone the site-config repository")

			head, err := siteRepo.Head()
			Expect(err).ToNot(HaveOccurred(), "failed to resolve the clone HEAD")

			Expect(head).To(Equal(revision),
				"git HEAD %s does not match the ArgoCD synced revision %s", head, revision)

			By("reading the worker node block and the HFS template from the clone")

			ciContent, err := siteRepo.ReadFile(tsparams.ClusterInstanceFile)
			Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance from the clone")

			hfsContent, err := siteRepo.ReadFile(tsparams.HostFirmwareSettingsFile)
			Expect(err).ToNot(HaveOccurred(), "failed to read the HFS template from the clone")

			savedBlock, err := transform.ExtractWorkerBlock(ciContent, worker)
			Expect(err).ToNot(HaveOccurred(), "failed to extract the worker block")

			Expect(savedBlock.Text).To(ContainSubstring("host-firmware-settings-cm"),
				"the worker node block does not reference the firmware settings ConfigMap")

			Expect(hfsContent).To(ContainSubstring(fmt.Sprintf("name: %q", worker)),
				"the HFS template is not named after the worker (BMO matches HFS to BMH by name)")

			for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
				Expect(hfsContent).To(ContainSubstring(key+":"),
					"the HFS template does not declare the payload setting %s", key)
			}

			By("checking that the ClusterInstance imageSet matches the live spoke version")

			imageSetRef, err := transform.ImageSetFromClusterInstance(ciContent)
			Expect(err).ToNot(HaveOccurred(), "failed to read the imageSet from the ClusterInstance")

			imageSetVersion, err := transform.ImageSetVersion(imageSetRef)
			Expect(err).ToNot(HaveOccurred(), "failed to parse the version of imageSet %s", imageSetRef)

			clusterVersion, err := cluster.GetOCPClusterVersion(SpokeAPIClient)
			Expect(err).ToNot(HaveOccurred(), "failed to read the spoke clusterversion")

			liveVersion := clusterVersion.Object.Status.Desired.Version

			imageSetMajorMinor, err := transform.MajorMinor(imageSetVersion)
			Expect(err).ToNot(HaveOccurred(), "failed to reduce the imageSet version %s", imageSetVersion)

			liveMajorMinor, err := transform.MajorMinor(liveVersion)
			Expect(err).ToNot(HaveOccurred(), "failed to reduce the live version %s", liveVersion)

			Expect(imageSetMajorMinor).To(Equal(liveMajorMinor),
				"ClusterInstance imageSet %s (%s) does not match the live spoke version %s: "+
					"a scale-out would install %s on the re-imaged worker. Bump "+
					"spec.clusterImageSetNameRef in git to the live version's imageSet.",
				imageSetRef, imageSetVersion, liveVersion, imageSetVersion)

			klog.V(tsparams.LogLevel).Infof("imageSet %s matches the live spoke version %s",
				imageSetRef, liveVersion)

			By("checking the spoke steady state A")

			Expect(helpers.WaitForNumberOfNodes(
				SpokeAPIClient, tsparams.ExpectedSteadyStateANodeCount, 5*time.Minute)).
				To(Succeed(), "spoke does not have %d Ready nodes", tsparams.ExpectedSteadyStateANodeCount)

			stable, err := helpers.IsClusterStable(SpokeAPIClient)
			Expect(err).ToNot(HaveOccurred(), "failed to check spoke stability")
			Expect(stable).To(BeTrue(), "spoke has unschedulable nodes")

			By("checking the hub steady state A (BMH, agents)")

			bmhList, err := bmh.List(HubAPIClient, spokeName)
			Expect(err).ToNot(HaveOccurred(), "failed to list BMHs on the hub")
			Expect(bmhList).To(HaveLen(tsparams.ExpectedSteadyStateANodeCount),
				"expected %d BMHs in %s", tsparams.ExpectedSteadyStateANodeCount, spokeName)

			for _, host := range bmhList {
				Expect(string(host.Definition.Status.Provisioning.State)).To(
					Or(Equal(tsparams.BMHProvisionedState), Equal(tsparams.BMHDetachedState)),
					"BMH %s is not provisioned", host.Definition.Name)
			}

			installedAgents, err := helpers.AgentInstalledCount(HubAPIClient, spokeName)
			Expect(err).ToNot(HaveOccurred(), "failed to count installed agents on the hub")
			Expect(installedAgents).To(Equal(tsparams.ExpectedSteadyStateANodeCount),
				"expected %d installed agents in %s", tsparams.ExpectedSteadyStateANodeCount, spokeName)

			By("checking that no CSRs are pending on the spoke")

			Expect(helpers.NoPendingCSRs(SpokeAPIClient)).To(Succeed(), "spoke has pending CSRs")

			By("checking that all spoke cluster operators are healthy")

			Expect(helpers.ClusterOperatorsHealthy(SpokeAPIClient)).To(Succeed(),
				"spoke has unhealthy cluster operators")

			By("checking the worker HostFirmwareSettings state")

			hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
			Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

			Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"),
				"worker HFS is not Valid")

			Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
				"worker HFS still detects a pending change")

			for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
				Expect(hfs.Spec.Settings).To(HaveKey(key),
					"worker HFS spec does not declare %s", key)
				Expect(hfs.Status.Settings[key]).To(
					Equal(intStrValue(hfs.Spec.Settings[key])),
					"worker HFS spec and status disagree on %s", key)
			}

			By("checking the worker BIOS out-of-band against the campaign baseline")

			bmcHost, err := transform.RedfishHostFromWorkerBlock(savedBlock.Text)
			Expect(err).ToNot(HaveOccurred(), "failed to parse the worker BMC host")

			if override := ZTPFWConfig.BMCHost; override != "" {
				bmcHost = override
			}

			bmcSecret := ZTPFWConfig.BMCSecretName
			if bmcSecret == "" {
				bmcSecret = spokeName + "-bmc-secret"
			}

			bmcUser, bmcPass, err := helpers.GetSpokeBMCredentials(HubAPIClient, bmcSecret, spokeName)
			Expect(err).ToNot(HaveOccurred(), "failed to read the BMC credentials from the hub secret")

			current, err := biosverify.GetBiosAttributes(bmcHost, bmcUser, bmcPass)
			Expect(err).ToNot(HaveOccurred(), "failed to read the BIOS attributes via Redfish")

			baseline, err := biosverify.BaselineAttributes()
			Expect(err).ToNot(HaveOccurred(), "failed to load the embedded BIOS baseline")

			allDiffs := biosverify.DiffAttributes(baseline, current)

			diffs := biosverify.FilterDiffs(allDiffs, biosverify.BookkeepingAttributes)

			klog.V(tsparams.LogLevel).Infof("BIOS diff vs baseline (all):\n%s", biosverify.FormatDiffs(allDiffs))
			klog.V(tsparams.LogLevel).Infof("BIOS diff vs baseline (excluding one-time-boot bookkeeping):\n%s",
				biosverify.FormatDiffs(diffs))

			Expect(diffs).To(BeEmpty(),
				"worker BIOS differs from the campaign baseline:\n%s", biosverify.FormatDiffs(diffs))
		})
})
