package nvidiasmi_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/monitors/nvidia/classify"
	"github.com/aws/eks-node-monitoring-agent/monitors/nvidia/nvidiasmi"
)

// TestParse classifies each fabric health sub-field fault against nvidia-smi
// output cut down from real B200 and L4 runs, so a wrong element name would
// read as "". The B200 file keeps two of the eight GPUs, with attached_gpus
// set to match.
func TestParse(t *testing.T) {
	const b200, l4 = "testdata/nvidia-smi-b200.xml", "testdata/nvidia-smi-l4.xml"
	for _, tc := range []struct {
		file    string
		gpus    uint
		mask    uint64
		reason  string
		message string
	}{
		{b200, 2, 0x40, "NvidiaFabricWarning", "GPU fabric health mask 0x40: access_timeout_recovery=1; nvidia-smi reports access_timeout_recovery False and fabric health summary Healthy on all 2 GPUs; GPU processes running: yes"},
		{b200, 2, 0x1, "NvidiaFabricError", `GPU fabric health mask 0x1: degraded_bw=1; nvidia-smi reports bandwidth "N/A" for GPU 00000000:51:00.0`},
		{b200, 2, 0x4, "NvidiaFabricError", `GPU fabric health mask 0x4: route_recovery=1; nvidia-smi reports route_recovery_in_progress "N/A" for GPU 00000000:51:00.0`},
		{b200, 2, 0x10, "NvidiaFabricError", `GPU fabric health mask 0x10: route_unhealthy=1; nvidia-smi reports route_unhealthy "N/A" for GPU 00000000:51:00.0`},
		{b200, 2, 0x200, "NvidiaFabricError", `GPU fabric health mask 0x200: incorrect_configuration=2; nvidia-smi reports incorrect_configuration "N/A" for GPU 00000000:51:00.0`},
		{l4, 1, 0x40, "NvidiaFabricError", `GPU fabric health mask 0x40: access_timeout_recovery=1; nvidia-smi fabric health summary for GPU 00000000:31:00.0: "N/A"`},
	} {
		t.Run(fmt.Sprintf("%s/0x%x", filepath.Base(tc.file), tc.mask), func(t *testing.T) {
			data, err := os.ReadFile(tc.file)
			require.NoError(t, err)
			check, err := nvidiasmi.Parse(data)
			require.NoError(t, err)
			got := classify.Classify(classify.NormalizedSignals{FabricHealthMask: &tc.mask, GPUCount: &tc.gpus, FabricCrossCheck: check})
			require.Len(t, got, 1)
			assert.Equal(t, tc.reason, got[0].Reason)
			assert.Equal(t, tc.message, got[0].Message)
		})
	}
}
