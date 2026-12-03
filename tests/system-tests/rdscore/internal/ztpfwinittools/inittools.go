// Package ztpfwinittools provides the initialized clients and configuration of the
// ZTP firmware suite: the spoke client from $KUBECONFIG, the hub client from
// ECO_RDSCORE_ZTPFW_KUBECONFIG_HUB, and the suite configuration. Import it with a
// dot import so the globals are directly available in the specs.
package ztpfwinittools

import (
	"os"
	"strings"

	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/internal/inittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfwconfig"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

var (
	// HubAPIClient provides API access to the hub cluster (ArgoCD, SiteConfig, BMO).
	HubAPIClient *clients.Settings
	// SpokeAPIClient provides API access to the spoke cluster under test.
	SpokeAPIClient *clients.Settings
	// SpokeName is the spoke cluster name, parsed from the kubeconfig server URL.
	SpokeName string
	// ZTPFWConfig provides access to the suite configuration.
	ZTPFWConfig *ztpfwconfig.ZTPFirmwareConfig
)

func init() {
	ZTPFWConfig = ztpfwconfig.NewZTPFirmwareConfig()

	// Skip cluster access when running unit tests.
	if os.Getenv("UNIT_TEST") == "true" {
		return
	}

	SpokeAPIClient = inittools.APIClient

	if ZTPFWConfig != nil && ZTPFWConfig.HubKubeconfig != "" {
		HubAPIClient = clients.New(ZTPFWConfig.HubKubeconfig)
	}

	if SpokeAPIClient != nil && SpokeName == "" {
		SpokeName = clusterNameFromKubeconfig(os.Getenv("KUBECONFIG"))
	}

	klog.V(4).Infof("ztpfw init: spoke=%q (client=%v) hub-client=%v",
		SpokeName, SpokeAPIClient != nil, HubAPIClient != nil)
}

// clusterNameFromKubeconfig derives the cluster name from the kubeconfig's server URL
// (expects `https://api.<cluster-name>.<domain>`), following the ran family convention.
func clusterNameFromKubeconfig(kubeconfigPath string) string {
	if kubeconfigPath == "" {
		return ""
	}

	rawConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath},
		&clientcmd.ConfigOverrides{CurrentContext: ""},
	).RawConfig()
	if err != nil {
		klog.V(4).Infof("failed to parse kubeconfig at %s: %v", kubeconfigPath, err)

		return ""
	}

	for _, cluster := range rawConfig.Clusters {
		splits := strings.Split(cluster.Server, ".")
		if len(splits) > 1 {
			return splits[1]
		}
	}

	return ""
}
