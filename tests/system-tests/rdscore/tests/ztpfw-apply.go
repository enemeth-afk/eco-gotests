package rds_core_system_test

import (
	"errors"
	"fmt"
	"net/netip"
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

var _ = Describe("ZTP Firmware Apply",
	Label(tsparams.LabelSuite, tsparams.LabelApplyTests), Ordered, func() {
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

			skipUnlessClustersPresent("apply")

			By("validating the mandatory scenario configuration")

			Expect(ZTPFWConfig).ToNot(BeNil(), "ZTP firmware config is nil")

			err := ZTPFWConfig.ValidateMandatory(true)
			Expect(err).ToNot(HaveOccurred(), "ZTP firmware apply configuration incomplete")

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
				By("scenario completed: git and hardware are left at the applied state " +
					"(the revert scenario flips them back)")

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

		// 24976 - Apply git-declared BIOS settings to the scale-out worker
		It("Applies git-declared BIOS firmware settings to the worker during scale-out",
			reportxml.ID("24976"),
			func() {
				By("P1: committing the values flip (inert on the deployed node)")

				hfsBefore, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to read the worker HFS before the flip")

				specBefore := intStrValue(hfsBefore.Spec.Settings[tsparams.TestPayloadProcCStates])

				klog.V(tsparams.LogLevel).Infof("P1 baseline: live HFS spec ProcCStates=%s", specBefore)

				hfsContent, err := siteRepo.ReadFile(tsparams.HostFirmwareSettingsFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the HFS template")

				flipped, err := transform.FlipFirmwareValues(hfsContent, map[string]string{
					tsparams.TestPayloadProcCStates: tsparams.PayloadValueApplied,
					tsparams.TestPayloadProcC1E:     tsparams.PayloadValueApplied,
				})
				Expect(err).ToNot(HaveOccurred(), "failed to flip the HFS template values")

				Expect(siteRepo.WriteFile(tsparams.HostFirmwareSettingsFile, flipped)).
					To(Succeed(), "failed to write the flipped HFS template")

				flipSHA, err := siteRepo.CommitAndPush(
					fmt.Sprintf("ztpfw apply: set %s/%s to %s",
						tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E,
						tsparams.PayloadValueApplied),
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

				By("P1: verifying the ConfigMap regenerated and the live HFS spec is untouched")

				fwCM, err := configmap.Pull(HubAPIClient, "host-firmware-settings-cm", spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to pull the firmware settings ConfigMap")

				cmContent := string(fwCM.Definition.Data[tsparams.HostFirmwareSettingsFile])
				Expect(cmContent).To(ContainSubstring(
					fmt.Sprintf("%s: %q", tsparams.TestPayloadProcCStates, tsparams.PayloadValueApplied)),
					"the regenerated ConfigMap does not carry the flipped value")

				// Create-time-only rendering: the deployed node's HFS spec is not touched by
				// the flip until the next CI-touching sync (findings F1/F2 of the campaign).
				hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

				Expect(intStrValue(hfs.Spec.Settings[tsparams.TestPayloadProcCStates])).To(
					Equal(specBefore),
					"the values flip must be inert on the deployed node (create-time rendering)")

				if ZTPFWConfig.StopAfterPhase == "p1" {
					klog.V(tsparams.LogLevel).Info("stop-after-phase p1 reached; rolling back")

					return
				}

				By("P2: commit A - annotating the worker for BMAC cleanup (documented flow)")

				// The officially documented scale-in (ztp-deleting-node-using-siteconfig.adoc)
				// is a two-commit sequence with a verification between: commit A adds ONLY the
				// remove-agent-and-node-on-delete annotation, the annotation is verified on the
				// LIVE BMH, and only then commit B adds pruneManifests (which deletes the BMH).
				// The ordering is what makes BMAC clean up the Agent automatically.
				ciContent, err := siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				annotated, err := transform.PrepAnnotate(ciContent, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to annotate the ClusterInstance for scale-in")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, annotated)).
					To(Succeed(), "failed to write the annotated ClusterInstance")

				annotateSHA, err := siteRepo.CommitAndPush("ztpfw scale-in commit A: annotate worker for BMAC cleanup",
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

				pruneSHA, err := siteRepo.CommitAndPush("ztpfw scale-in commit B: prune worker BMH",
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

				By("P2: verifying SiteConfig patched the flipped values onto the surviving HFS")

				Eventually(func() (string, error) {
					hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
					if err != nil {
						return "", err
					}

					return intStrValue(hfs.Spec.Settings[tsparams.TestPayloadProcCStates]), nil
				}, tsparams.SiteConfigSettleTime, 15*time.Second).Should(Equal(tsparams.PayloadValueApplied),
					"SiteConfig did not patch the flipped values onto the surviving HFS at the prune sync")

				By("P2: verifying the Agent cleanup (BMAC fires per the docs; manual delete is the fallback)")

				// The docs promise the Agent is deleted automatically because the annotation
				// was verified on the live BMH before the prune. Only if it lingers past the
				// budget do we fall back to the campaign's manual remediation (and log that
				// BMAC did not fire - that would be a finding, not expected behavior).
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

				// Ready-only count: the lab's enforce-mode gateway-label policy re-creates a
				// bare NotReady node object after the documented scale-in deleted it (see
				// scaling-flow-official.md §5.7), so a plain object count would never reach 4.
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

				removeSHA, err := siteRepo.CommitAndPush("ztpfw scale-in: remove worker node",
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

				hfs, err = helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "the HFS must survive the BMH deletion")
				Expect(intStrValue(hfs.Spec.Settings[tsparams.TestPayloadProcCStates])).To(
					Equal(tsparams.PayloadValueApplied),
					"the surviving HFS must carry the flipped spec for the next BMH to adopt")

				if ZTPFWConfig.StopAfterPhase == "p2" {
					klog.V(tsparams.LogLevel).Info("stop-after-phase p2 reached; rolling back")

					return
				}

				By("P3: committing the worker node block re-add (carries the firmware templateRef)")

				ciContent, err = siteRepo.ReadFile(tsparams.ClusterInstanceFile)
				Expect(err).ToNot(HaveOccurred(), "failed to read the ClusterInstance")

				readded, err := transform.ReAddWorkerBlock(ciContent, savedBlock, worker)
				Expect(err).ToNot(HaveOccurred(), "failed to re-add the worker block")

				Expect(siteRepo.WriteFile(tsparams.ClusterInstanceFile, readded)).
					To(Succeed(), "failed to write the re-added ClusterInstance")

				readdSHA, err := siteRepo.CommitAndPush("ztpfw scale-out: re-add worker node",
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

				Expect(scalecycle.FixStuckPreprovisioningImage(
					HubAPIClient, worker, spokeName)).
					To(Succeed(), "failed to unblock a stuck PreprovisioningImage")

				By("P3: waiting for the firmware apply during preparing (ChangeDetected True to False)")

				// The HFS was adopted by the new BMH with the flipped spec; BMO pushes the
				// BIOS settings during preparing (1-2 reboots, ~10 minutes observed).
				Eventually(func() (string, error) {
					hfs, err := helpers.GetHFS(HubAPIClient, worker, spokeName)
					if err != nil {
						return "", err
					}

					klog.V(tsparams.LogLevel).Infof(
						"firmware apply progress: ChangeDetected=%s live=%v",
						helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected),
						hfs.Status.Settings[tsparams.TestPayloadProcCStates])

					return hfs.Status.Settings[tsparams.TestPayloadProcCStates], nil
				}, tsparams.PreparingWithFirmwareTimeout, 15*time.Second).Should(
					Equal(tsparams.PayloadValueApplied),
					"the BIOS settings were not applied during preparing")

				By("P3: waiting for the worker to fully join (RE-IMAGE finishing on symptom detection)")

				// The firmware-apply reboot makes assisted re-install the host: expect the
				// full finishing path (CSR approvals, OVN annotation cleanup, MCD bootstrap).
				// The gate requires BMH provisioned + agent installed + node Ready, so the
				// old-OS node object (inverted join ordering) cannot satisfy it early.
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

				// The operators need settling time after the worker rejoins (monitoring
				// reschedules its pods onto the node; ~10 min observed, campaign notes #9).
				Eventually(func() error {
					return helpers.ClusterOperatorsHealthy(SpokeAPIClient)
				}, 15*time.Minute, 30*time.Second).Should(Succeed(),
					"spoke has unhealthy cluster operators")

				By("P4: verifying the HFS end state (spec == status, valid, applied)")

				hfs, err = helpers.GetHFS(HubAPIClient, worker, spokeName)
				Expect(err).ToNot(HaveOccurred(), "failed to get the worker HFS")

				Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionValid)).To(Equal("True"),
					"worker HFS is not Valid after the apply")

				Expect(helpers.HFSCondition(hfs, tsparams.HFSConditionChangeDetected)).To(Equal("False"),
					"worker HFS still detects a pending change after the apply")

				for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
					Expect(hfs.Status.Settings[key]).To(
						Equal(tsparams.PayloadValueApplied),
						"HFS status not applied for %s", key)
				}

				By("P4: verifying the BIOS out-of-band (payload keys changed vs baseline)")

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

				for _, key := range []string{tsparams.TestPayloadProcCStates, tsparams.TestPayloadProcC1E} {
					diff := findDiff(diffs, key)
					Expect(diff).ToNot(BeNil(), "payload key %s did not change on the iDRAC", key)
					Expect(diff.After).To(Equal(tsparams.PayloadValueApplied),
						"payload key %s has an unexpected value on the iDRAC", key)
				}

				// The firmware apply reboots leave one-time-boot bookkeeping attributes
				// behind occasionally; tolerate up to two non-payload diffs.
				Expect(len(diffs)).To(BeNumerically("<=", 4),
					"more attributes changed than the payload plus bookkeeping:\n%s",
					biosverify.FormatDiffs(diffs))

				completed = true
			})
	})

// findDiff returns the diff entry for the attribute, or nil.
func findDiff(diffs []biosverify.AttributeDiff, attribute string) *biosverify.AttributeDiff {
	for i := range diffs {
		if diffs[i].Attribute == attribute {
			return &diffs[i]
		}
	}

	return nil
}
