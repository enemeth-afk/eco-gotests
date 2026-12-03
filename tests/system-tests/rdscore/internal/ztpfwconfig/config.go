// Package ztpfwconfig provides the environment-variable configuration of the
// ZTP firmware scale-out suite (git-declared HostFirmwareSettings applied to a
// bare-metal worker during a GitOps ZTP scale-out).
package ztpfwconfig

import (
	"fmt"
	"strings"

	"github.com/kelseyhightower/envconfig"
)

// ZTPFirmwareConfig contains the suite configuration. The git repository itself is
// discovered at runtime from the ArgoCD application source; only the credentials,
// names and access paths are configured here.
type ZTPFirmwareConfig struct {
	// HubKubeconfig is the path to the hub cluster kubeconfig (the cluster that runs
	// ArgoCD, SiteConfig and the assisted/BMO controllers).
	HubKubeconfig string `envconfig:"ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB"`
	// GitUser is the username for HTTP push to the site-config git repository.
	GitUser string `envconfig:"ECO_RDSCORE_ZTPFW_GIT_USER"`
	// GitToken is the token/password for HTTP push to the site-config git repository.
	GitToken string `envconfig:"ECO_RDSCORE_ZTPFW_GIT_TOKEN"`
	// ArgoCDApp is the name of the ArgoCD application on the hub that syncs the
	// site-config repository. Defaults to "clusters".
	ArgoCDApp string `default:"clusters" envconfig:"ECO_RDSCORE_ZTPFW_ARGOCD_APP"`
	// WorkerHostname is the FQDN of the scale-out worker node (== BMH/HFS name).
	WorkerHostname string `envconfig:"ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME"`
	// GitCommitName and GitCommitEmail define the git identity used for the test commits.
	GitCommitName  string `default:"eco-gotests" envconfig:"ECO_RDSCORE_ZTPFW_GIT_NAME"`
	GitCommitEmail string `default:"eco-gotests@localhost" envconfig:"ECO_RDSCORE_ZTPFW_GIT_EMAIL"`
	// BMCSecretName is the name of the hub secret holding the scale-out worker's BMC
	// (Redfish) credentials. Defaults to "<spoke-name>-bmc-secret".
	BMCSecretName string `envconfig:"ECO_RDSCORE_ZTPFW_BMC_SECRET"`
	// BMCHost optionally overrides the BMC address of the scale-out worker. When empty,
	// it is parsed from the worker node's bmcAddress in the cloned site-config repository.
	BMCHost string `envconfig:"ECO_RDSCORE_ZTPFW_BMC_HOST"`
	// StopAfterPhase optionally stops the apply scenario after a given phase for
	// validation runs. Valid values: "p1" (after the inert values-flip commit), "p2"
	// (after scale-in), "p3" (after scale-out). Empty runs all phases.
	StopAfterPhase string `envconfig:"ECO_RDSCORE_ZTPFW_STOP_AFTER_PHASE"`
}

// NewZTPFirmwareConfig loads the suite configuration from the environment.
func NewZTPFirmwareConfig() *ZTPFirmwareConfig {
	var config ZTPFirmwareConfig

	if err := envconfig.Process("", &config); err != nil {
		return nil
	}

	return &config
}

// ValidateMandatory returns an error listing any mandatory settings for the mutating
// scenarios that are unset. Read-only scenarios (preflight) do not require the git
// credentials.
func (c *ZTPFirmwareConfig) ValidateMandatory(requireGitCreds bool) error {
	if c == nil {
		return fmt.Errorf("ZTP firmware config is nil")
	}

	var missing []string

	if c.HubKubeconfig == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB")
	}

	if c.WorkerHostname == "" {
		missing = append(missing, "ECO_RDSCORE_ZTPFW_WORKER_HOSTNAME")
	}

	if requireGitCreds {
		if c.GitUser == "" {
			missing = append(missing, "ECO_RDSCORE_ZTPFW_GIT_USER")
		}

		if c.GitToken == "" {
			missing = append(missing, "ECO_RDSCORE_ZTPFW_GIT_TOKEN")
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("missing required ZTP firmware configuration: %s", strings.Join(missing, ", "))
	}

	return nil
}
