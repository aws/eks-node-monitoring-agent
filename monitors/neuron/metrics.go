package neuron

import (
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var hardwareErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "neuron_hardware_errors_total",
	Help: "Neuron hardware error reports observed in the kernel log since agent startup.",
}, []string{"neuron_device_index", "error_type", "repair_action"})

func init() {
	metrics.Registry.MustRegister(hardwareErrors)
}

// Example runtime record: NEURON_HW_ERR=SRAM_UNCORRECTABLE_ERROR nd-id=0 nc-id=1 action=TERMINATE_INSTANCE
// nd-id is local to the node. Never use serial numbers, hostnames or arbitrary
// kernel log strings as labels. Node metadata belongs on the scrape target.
func recordHardwareError(line string) {
	// /dev/kmsg prefixes the message with a semicolon-delimited header.
	if header, message, ok := strings.Cut(line, ";"); ok && !strings.Contains(header, "NEURON_HW_ERR=") {
		line = message
	}
	device, action := "unknown", ""
	var code string
	for field := range strings.FieldsSeq(line) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "NEURON_HW_ERR":
			code = value
		case "nd-id":
			// Limit the number of distinct device labels even for malformed input.
			if index, err := strconv.ParseUint(value, 10, 8); err == nil {
				device = strconv.FormatUint(index, 10)
			}
		case "action":
			switch value {
			case "TERMINATE_INSTANCE":
				action = "replace"
			case "REBOOT_INSTANCE", "RESET_DEVICE":
				action = "repairable"
			default:
				action = "unknown"
			}
		}
	}

	var kind string
	switch code {
	case "HBM_UNCORRECTABLE_ERROR":
		kind = "hbm"
	case "SRAM_UNCORRECTABLE_ERROR":
		kind = "sram"
	case "NC_UNCORRECTABLE_ERROR":
		kind = "neuroncore"
	case "DMA_ERROR":
		kind = "dma"
	case "FABRIC_ERROR":
		kind = "fabric"
	case "LINK_ERROR":
		kind = "link"
	default:
		return
	}
	// When the runtime omits an action, EKS documents replacement for
	// the four existing Neuron conditions. Fabric and link are metrics only.
	if action == "" {
		action = "replace"
		if kind == "fabric" || kind == "link" {
			action = "unknown"
		}
	}
	hardwareErrors.WithLabelValues(device, kind, action).Inc()
}
