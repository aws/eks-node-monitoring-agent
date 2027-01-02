package neuron

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestNeuronHardwareErrors(t *testing.T) {
	hardwareErrors.Reset()
	t.Cleanup(hardwareErrors.Reset)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(hardwareErrors)
	mgr := &mockManager{}
	m := &neuronMonitor{manager: mgr}

	for _, line := range []string{
		"unrelated message nd-id=0",
		"kernel: NEURON_HW_ERR=NOT_A_KNOWN_ERROR nd-id=1",
		"kernel: OTHER_NEURON_HW_ERR=DMA_ERROR nd-id=8",
		"kernel: NEURON_HW_ERR=DMA_ERROR_EXTRA nd-id=9",
	} {
		require.NoError(t, m.handleNeuron(line))
	}
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, families)

	for _, line := range []string{
		"kernel: NEURON_HW_ERR=SRAM_UNCORRECTABLE_ERROR nd-id=2 nc-id=0 serial-num=private action=TERMINATE_INSTANCE",
		"kernel: NEURON_HW_ERR=SRAM_UNCORRECTABLE_ERROR nc-id=4 nd-id=02",
		"kernel: NEURON_HW_ERR=SRAM_UNCORRECTABLE_ERROR nd-id=3",
		"kernel: NEURON_HW_ERR=HBM_UNCORRECTABLE_ERROR nd-id=2",
		"kernel: NEURON_HW_ERR=NC_UNCORRECTABLE_ERROR nd-id=0",
		"kernel: NEURON_HW_ERR=DMA_ERROR affecting neuron devices",
		"kernel: NEURON_HW_ERR=DMA_ERROR nd-id=256 action=unexpected",
		"kernel: NEURON_HW_ERR=DMA_ERROR nd-id=bad action=unexpected",
		"kernel: NEURON_HW_ERR=FABRIC_ERROR nd-id=3 action=REBOOT_INSTANCE",
		"kernel: NEURON_HW_ERR=LINK_ERROR nd-id=3 action=RESET_DEVICE",
		"3,100,12345,-;NEURON_HW_ERR=LINK_ERROR nd-id=0",
	} {
		require.NoError(t, m.handleNeuron(line))
	}
	// Fabric and link reports must not introduce new repair triggers.
	require.Len(t, mgr.notifications, 8)
	mgr.err = errors.New("notify failed")
	require.ErrorIs(t, m.handleNeuron("kernel: NEURON_HW_ERR=DMA_ERROR nd-id=2"), mgr.err)

	families, err = reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Equal(t, "neuron_hardware_errors_total", families[0].GetName())
	got := map[[3]string]float64{}
	for _, metric := range families[0].Metric {
		labels := map[string]string{}
		for _, pair := range metric.Label {
			labels[pair.GetName()] = pair.GetValue()
		}
		require.Len(t, labels, 3)
		key := [3]string{labels["neuron_device_index"], labels["error_type"], labels["repair_action"]}
		got[key] = metric.GetCounter().GetValue()
	}
	require.Equal(t, map[[3]string]float64{
		{"2", "sram", "replace"}:       2,
		{"3", "sram", "replace"}:       1,
		{"2", "hbm", "replace"}:        1,
		{"0", "neuroncore", "replace"}: 1,
		{"unknown", "dma", "replace"}:  1,
		{"unknown", "dma", "unknown"}:  2,
		{"3", "fabric", "repairable"}:  1,
		{"3", "link", "repairable"}:    1,
		{"0", "link", "unknown"}:       1,
		{"2", "dma", "replace"}:        1,
	}, got)
}
