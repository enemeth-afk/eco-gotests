package rds_core_system_test

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/bmh"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/biosverify"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/gitops"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/helpers"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/scalecycle"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/transform"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfwinittools"
	"k8s.io/klog/v2"
)

var _ = Describe("ZTP Firmware Revert",
	Label(tsparams.LabelSuite, tsparams.LabelRevertTests), Ordered, func() {
		var (
			siteRepo    *gitops.SiteRepo
			baselineSHA string
			savedBlock  transform.WorkerBlock
			workerIPs   []netip.Addr
			spokeName   string
			worker      string
			completed   bool
		)

		BeforeAll(func() {
			By("checking that the required clusters are present")

			skipUnlessClustersPresent("revert")

			By("validating the mandatory scenario configuration")

			Expect(ZTPFWConfig).ToNot(BeNil(), "ZTP firmware config is nil")

			err := ZTPFWConfig.ValidateMandatory(true)
			Expect(err).ToNot(HaveOccurred(), "ZTP firmware revert configuration incomplete")

			spokeName = SpokeName
			Expect(spokeName).ToNot(BeEmpty(), "spoke name could not be derived from KUBECONFIG")

			worker = ZTPFWConfig.WorkerHostname

			By("cloning the site-config repository at the synced baseline")

			siteRepo, err = gitops.CloneSiteRepo(
				HubAPIClient,
				ZTPFWConfig.ArgoCDApp,
				tsparams.OpenshiftGitOpsNamespace,
				spokeName,
				GinkgoT().TempDir(),
				ZTPFWConfig.GitUser,
				ZTPFWConfig.GitToken,
				ZTPFWConfig.GitCommitName,
				ZTPFWConfig.GitCommitEmail,
			)
			Expect(err).ToNot(HaveOccurred(), "failed to clone the site-config repository")

			baselineSHA, err = siteRepo.Head()
			Expect(err).ToNot(HaveOccurred(), "failed to resolve the baseline HEAD")

			revision, syncStatus, _, err := gitops.CurrentAppRevision(
				HubAPIClient, ZTPFWConfig.ArgoCDApp, tsparams.OpenshiftGitOpsNamespace)
			Expect(err).ToNot(HaveOccurred(), "failed to read the ArgoCD application state")
			Expect(syncStatus).To(Equal("Synced"), "ArgoCD application is not Synced at scenario start")
			Expect(revision).To(Equal(baselineSHA),
				"git HEAD %s does not match the ArgoCD synced revision %s", baselineSHA, revision)

			klog.V(tsparams.LogLevel).Infof("scenario baseline: spoke %s, worker %s, git %s",
				spokeName, worker, baselineSHA)

			By("saving the worker node block (it carries the firmware templateRef)")

			ciContent, err := siteRepo.ReadFile(tsparams.ClusterInstanceFile)
			Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

			savedBlock, err = transform.ExtractWorkerBlock(ciContent, worker)
			Expect(err).ToNot(HaveOccurred(), "failed to extract the worker block")
			workerIPs, err = savedBlock.StaticIPs()
			Expect(err).ToNot(HaveOccurred(), "failed to read the worker's declared network addresses")
		})

		AfterAll(func() {
			if !siteRepo.HasPushed() {
				return
			}

			if completed {
				By("scenario completed: the hardware is back at the baseline state")

				return
			}

			By("rolling the site-config repository back to the scenario baseline")

			err := siteRepo.Rollback(baselineSHA)
			Expect(err).ToNot(HaveOccurred(), "failed to roll back the scenario's Git changes")

			err = gitops.WaitForRevisionSynced(
				HubAPIClient,
				ZTPFWConfig.ArgoCDApp,
				tsparams.OpenshiftGitOpsNamespace,
				baselineSHA,
				tsparams.ArgoCDSyncTimeout,
				tsparams.ArgoCDSyncPollInterval,
			)
			Expect(err).ToNot(HaveOccurred(), "failed to wait for the rollback sync")

			klog.V(tsparams.LogLevel).Info("Git rollback synced; node and BIOS recovery are not verified by this step")
		})

		// 24977 - Revert git-declared BIOS settings back to the baseline (TC5)
		It("Reverts the worker BIOS firmware settings to the baseline through a scale cycle",
			reportxml.ID("24977"),
			func() {
				By("P1: ensuring the git profile carries the baseline values")

				hfsContent, err := siteRepo.ReadFile(tsparams.HostFirmwareSettingsFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the HFS template")

				wantValues := map[string]string{
					tsparams.TestPayloadProcCStates: tsparams.PayloadValueBaseline,
					tsparams.TestPayloadProcC1E:     tsparams.PayloadValueBaseline,
				}

				if !hfsTemplateHasValues(hfsContent, wantValues) {
					By("P1: committing the values flip back to the baseline")

					flipped, err := transform.FlipFirmwareValues(hfsContent, wantValues)
					Expect(err).ToNot(HaveOccurred(), "failed to flip the HFS template values")

					Expect(siteRepo.WriteFile(tsparams.HostFirmwareSettingsFile, flipped)).
						To(Succeed(), "failed to write the flipped HFS template")

					flipSHA, err := siteRepo.CommitAndPush(
						fmt.Sprintf("ztpfw revert: set %s/%s to %s",
							tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E,
							tsparams.PayloadValueBaseline),
						tsparams.HostFirmwareSettingsFile)
					Expect(err).ToNot(HaveOccurred(), "failed to commit and push the values flip")

					Expect(gitops.WaitForRevisionSynced(
						HubAPIClient,
						ZTPFWConfig.ArgoCDApp,
						tsparams.OpenshiftGitOpsNamespace,
						flipSHA,
						tsparams.ArgoCDSyncTimeout,
						tsparams.ArgoCDSyncPollInterval,
					)).To(Succeed(), "ArgoCD did not sync the values flip")
				} else {
					klog.V(tsparams.LogLevel).Info(
						"git already carries the baseline values (e.g. after an apply-run rollback); " +
							"the cycle itself delivers the revert")
				}

				fwCM, err := configmap.Pull(HubAPIClient, "host-firmware-settings-cm", spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to pull the firmware settings ConfigMap")

				cmContent := string(fwCM.Definition.Data[tsparams.HostFirmwareSettingsFile])
				Expect(cmContent).To(ContainSubstring(
					fmt.Sprintf("%s: %q", tsparams.TestPayloadProcCStates, tsparams.PayloadValueBaseline)),
					"the ConfigMap does not carry the baseline value")

				hfsBefore, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to read the worker HFS before the cycle")

				klog.V(tsparams.LogLevel).Infof("P1 baseline: live HFS spec ProcCStates=%s (hardware revert pending)",
					intStrValue(hfsBefore.Spec.Settings[tsparams.TestPayloadProcCStates]))

				By("P2: commit A - annotating the worker for BMAC cleanup (documented flow)")

				ciContent, err := siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				annotated, err := transform.PrepAnnotate(ciContent, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to annotate the ClusterInstance for scale-in")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, annotated)).
					To(Succeed(), "failed to write the annotated ClusterInstance")

				annotateSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in A: annotate worker for BMAC cleanup",
					tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to commit and push the scale-in annotation")

				Expect(gitops.WaitForRevisionSynced(
					HubAPIClient,
					ZTPFWConfig.ArgoCDApp,
					tsparams.OpenshiftGitOpsNamespace,
					annotateSHA,
					tsparams.ArgoCDSyncTimeout,
					tsparams.ArgoCDSyncPollInterval,
				)).To(Succeed(), "ArgoCD did not sync the scale-in annotation")

				By("P2: verifying the annotation landed on the live BMH (documented step)")

				bareMetalHost, err := bmh.Pull(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to pull the worker BMH")

				_, err = bareMetalHost.WaitUntilAnnotationExists(
					tsparams.RemoveAgentAnnotation, tsparams.BMHAnnotationTimeout)
				Expect(err).ToNot(HaveOccurred(),
					"the remove-agent annotation did not land on the live BMH (commit A of the documented flow)")

				By("P2: commit B - adding pruneManifests (the BMH is pruned at this sync)")

				ciContent, err = siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				pruned, err := transform.PrepPrune(ciContent, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to prep the ClusterInstance prune")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, pruned)).
					To(Succeed(), "failed to write the pruned ClusterInstance")

				pruneSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in B: prune worker BMH",
					tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to commit and push the scale-in prune")

				Expect(gitops.WaitForRevisionSynced(
					HubAPIClient,
					ZTPFWConfig.ArgoCDApp,
					tsparams.OpenshiftGitOpsNamespace,
					pruneSHA,
					tsparams.ArgoCDSyncTimeout,
					tsparams.ArgoCDSyncPollInterval,
				)).To(Succeed(), "ArgoCD did not sync the scale-in prune")

				By("P2: waiting for pruneManifests to delete the worker BMH")

				Expect(scalecycle.WaitForBMHDeleted(
					HubAPIClient, worker, spokeName, tsparams.BMHPruneTimeout)).
					To(Succeed(), "the worker BMH was not pruned at the prune sync")

				By("P2: verifying SiteConfig patched the baseline values onto the surviving HFS")

				Eventually(func() (string, error) {
					hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
					if err != nil {
						return "", err
					}

					return intStrValue(hfs.Spec.Settings[tsparams.TestPayloadProcCStates]), nil
				}, tsparams.SiteConfigSettleTime, 15*time.Second).Should(Equal(tsparams.PayloadValueBaseline),
					"SiteConfig did not patch the baseline values onto the surviving HFS at the prune sync")

				By("P2: verifying the Agent cleanup (BMAC fires per the docs; manual delete is the fallback)")

				err = scalecycle.WaitForAgentDeleted(HubAPIClient, worker, spokeName, tsparams.AgentGoneTimeout)
				if errors.Is(err, scalecycle.ErrAgentStillPresent) {
					klog.V(tsparams.LogLevel).Infof(
						"BMAC did not delete the worker agent within %s; falling back to manual deletion: %v",
						tsparams.AgentGoneTimeout, err)

					Expect(scalecycle.DeleteAgentByBMHLabel(HubAPIClient, worker, spokeName)).
						To(Succeed(), "failed to delete the leftover agent")
				} else {
					Expect(err).ToNot(HaveOccurred(), "could not verify automatic Agent cleanup")
				}

				Expect(helpers.WaitForNumberOfReadyNodes(
					SpokeAPIClient, tsparams.ExpectedSteadyStateBNodeCount, tsparams.ScaleInSteadyTimeout)).
					To(Succeed(), "the spoke did not converge to steady state B (4 Ready nodes)")

				By("P2: commit C - removing the worker node block (git consistency)")

				ciContent, err = siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				removed, err := transform.RemoveWorkerBlock(ciContent, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to remove the worker block")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, removed)).
					To(Succeed(), "failed to write the node-less ClusterInstance")

				removeSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-in C: remove worker node",
					tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to commit and push the node removal")

				Expect(gitops.WaitForRevisionSynced(
					HubAPIClient,
					ZTPFWConfig.ArgoCDApp,
					tsparams.OpenshiftGitOpsNamespace,
					removeSHA,
					tsparams.ArgoCDSyncTimeout,
					tsparams.ArgoCDSyncPollInterval,
				)).To(Succeed(), "ArgoCD did not sync the node removal")

				By("P2: deleting the lingering InfraEnv and verifying the HFS survives")

				Expect(scalecycle.DeleteInfraEnv(HubAPIClient, worker, spokeName)).
					To(Succeed(), "failed to delete the lingering InfraEnv")

				hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "the HFS must survive the BMH deletion")
				Expect(intStrValue(hfs.Spec.Settings[tsparams.TestPayloadProcCStates])).To(
					Equal(tsparams.PayloadValueBaseline),
					"the surviving HFS must carry the baseline spec for the next BMH to adopt")

				By("P3: committing the worker node block re-add (carries the firmware templateRef)")

				ciContent, err = siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				readded, err := transform.ReAddWorkerBlock(ciContent, savedBlock, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to re-add the worker block")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, readded)).
					To(Succeed(), "failed to write the re-added ClusterInstance")

				readdSHA, err := siteRepo.CommitAndPush("ztpfw revert scale-out: re-add worker node",
					tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to commit and push the node re-add")

				Expect(gitops.WaitForRevisionSynced(
					HubAPIClient,
					ZTPFWConfig.ArgoCDApp,
					tsparams.OpenshiftGitOpsNamespace,
					readdSHA,
					tsparams.ArgoCDSyncTimeout,
					tsparams.ArgoCDSyncPollInterval,
				)).To(Succeed(), "ArgoCD did not sync the node re-add")

				By("P3: winning the BMH inspection-skip annotate race")

				Expect(scalecycle.WaitForBMHAndAnnotateInspectionSkip(
					HubAPIClient, worker, spokeName, tsparams.BMHAppearTimeout)).
					To(Succeed(), "failed to annotate the fresh BMH before inspection started")

				Expect(scalecycle.FixStuckPreprovisioningImage(HubAPIClient, worker, spokeName)).
					To(Succeed(), "failed to unblock a stuck PreprovisioningImage")

				By("P3: waiting for the firmware revert during preparing (ChangeDetected True to False)")

				Eventually(func() (string, error) {
					hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
					if err != nil {
						return "", err
					}

					klog.V(tsparams.LogLevel).Infof(
						"firmware revert progress: ChangeDetected=%s live=%v",
						helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected),
						hfs.Status.Settings[tsparams.TestPayloadProcCStates])

					return hfs.Status.Settings[tsparams.TestPayloadProcCStates], nil
				}, tsparams.PreparingWithFirmwareTimeout, 15*time.Second).Should(
					Equal(tsparams.PayloadValueBaseline),
					"the BIOS settings were not reverted during preparing")

				By("P3: waiting for the worker to fully join (RE-IMAGE finishing on symptom detection)")

				Expect(helpers.WaitForNodeJoin(
					HubAPIClient, SpokeAPIClient, worker, worker, spokeName, workerIPs,
					tsparams.ScaleOutReadyTimeout)).
					To(Succeed(), "the worker did not fully join the spoke")

				Expect(helpers.WaitForCrioMetricsPod(
					SpokeAPIClient, worker, tsparams.CrioMetricsPodTimeout)).
					To(Succeed(), "the crio metrics pod did not start running")

				By("P4: verifying steady state A")

				Expect(helpers.WaitForNumberOfReadyNodes(
					SpokeAPIClient, tsparams.ExpectedSteadyStateANodeCount, 5*time.Minute)).
					To(Succeed(), "the spoke did not return to 5 Ready nodes")

				Expect(helpers.WaitAgentsInstalled(
					HubAPIClient, spokeName, tsparams.ExpectedSteadyStateANodeCount, 10*time.Minute)).
					To(Succeed(), "not all agents report Installed")

				Expect(helpers.NoPendingCSRs(SpokeAPIClient)).To(Succeed(), "spoke has pending CSRs")

				// The operators need settling time after the worker rejoins.
				Eventually(func() error {
					return helpers.ClusterOperatorsHealthy(SpokeAPIClient)
				}, 15*time.Minute, 30*time.Second).Should(Succeed(),
					"spoke has unhealthy cluster operators")

				By("P4: verifying the HFS end state (spec == status at the baseline)")

				hfs, err = helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

				Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"),
					"worker HFS is not Valid after the revert")

				Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
					"worker HFS still detects a pending change after the revert")

				for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
					Expect(hfs.Status.Settings[key]).To(
						Equal(tsparams.PayloadValueBaseline),
						"HFS status not reverted for %s", key)
				}

				By("P4: verifying the BIOS out-of-band (full restoration to the baseline)")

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
				Expect(err).ToNot(HaveOccurred(), "failed to read the BMC credentials")

				current, err := biosverify.GetBiosAttributes(bmcHost, bmcUser, bmcPass)
				Expect(err).ToNot(HaveOccurred(), "failed to read the BIOS attributes via Redfish")

				baseline, err := biosverify.BaselineAttributes()
				Expect(err).ToNot(HaveOccurred(), "failed to load the embedded BIOS baseline")

				diffs := biosverify.DiffAttributes(baseline, current)

				klog.V(tsparams.LogLevel).Infof("BIOS diff vs baseline:\n%s", biosverify.FormatDiffs(diffs))

				// The payload keys must be back at the baseline; the only tolerated
				// remainder is the iDRAC one-time-boot bookkeeping (the boot-sequence
				// pointer advances with every firmware-apply reboot and does not rewind -
				// observed live, consistent with the campaign's cycle-2 evidence).
				for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
					Expect(current[key]).To(Equal(baseline[key]),
						"payload key %s was not reverted on the iDRAC", key)
				}

				bookkeeping := map[string]bool{
					"OneTimeUefiBootSeqDev": true,
					"SetBootOrderEn":        true,
				}

				for _, diff := range diffs {
					Expect(bookkeeping).To(HaveKey(diff.Attribute),
						"unexpected attribute differs from the baseline: %s %q -> %q",
						diff.Attribute, diff.Before, diff.After)
				}

				completed = true
			})
	})

// hfsTemplateHasValues reports whether the HFS template text already carries the
// wanted values for every key.
func hfsTemplateHasValues(hfsContent string, values map[string]string) bool {
	for key, value := range values {
		if !strings.Contains(hfsContent, fmt.Sprintf("%s: %q", key, value)) {
			return false
		}
	}

	return true
}
