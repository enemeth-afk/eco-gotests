package rds_core_system_test

import (
	"fmt"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/helpers"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfwinittools"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// intStrValue renders an HFS desired-setting value (IntOrString) as a plain string.
func intStrValue(value intstr.IntOrString) string {
	if value.Type == intstr.String {
		return value.StrVal
	}

	return strconv.Itoa(value.IntValue())
}

// skipUnlessClustersPresent skips the scenario when the ZTP firmware
// configuration or one of the required hub/spoke clients is absent. This keeps
// the scenarios silent when the rdscore suite runs without the ztpfirmware
// environment; a partially configured environment still fails the mandatory
// validation in the scenario setup instead of skipping.
func skipUnlessClustersPresent(scenario string) {
	if ZTPFWConfig == nil || !helpers.AreClustersPresent(HubAPIClient, SpokeAPIClient) {
		Skip(fmt.Sprintf(
			"ZTP firmware %s skipped: not all of the required clusters are present", scenario))
	}
}
