package instanceinfo

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLoadEmbeddedInstanceInfo(t *testing.T) {
	lookup := loadEmbeddedInstanceInfo()
	assert.NotEmpty(t, lookup, "embedded instance info should not be empty")

	tests := []struct {
		instanceType      string
		expectedGPUs      uint
		hostFabricManager bool
		gpuDirectRDMA     bool
	}{
		{"g6e.12xlarge", 4, false, false},
		{"g6e.48xlarge", 8, false, false},
		{"g5.2xlarge", 1, false, false},
		{"p5.48xlarge", 8, true, true},
		{"p5.4xlarge", 1, false, false},
		{"p4d.24xlarge", 8, false, false},
		{"p6-b200.48xlarge", 8, true, true},
		{"p6e-gb200.36xlarge", 4, false, true},
		{"g4dn.metal", 8, false, false},
		{"g4dn.8xlarge", 1, false, false},
		{"g7e.12xlarge", 2, false, true},
	}

	for _, tt := range tests {
		t.Run(tt.instanceType, func(t *testing.T) {
			info, ok := lookup[tt.instanceType]
			assert.True(t, ok, "instance type %s should be in embedded data", tt.instanceType)
			assert.Equal(t, tt.expectedGPUs, info.NvidiaGPUCount)
			assert.Equal(t, tt.hostFabricManager, info.HostFabricManager)
			assert.Equal(t, tt.gpuDirectRDMA, info.GPUDirectRDMA)
			assert.Equal(t, tt.instanceType, info.InstanceType)
		})
	}
}

func TestLoadEmbeddedInstanceInfoMissingType(t *testing.T) {
	lookup := loadEmbeddedInstanceInfo()
	_, ok := lookup["m5.xlarge"]
	assert.False(t, ok, "non-GPU instance type should not be in embedded data")
}
