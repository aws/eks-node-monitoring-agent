package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/aws/eks-node-monitoring-agent/pkg/config"
)

func TestIpamdIntrospectionURL(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, "")
		assert.Equal(t, "http://localhost:61679/v1/", config.IpamdIntrospectionURL())
	})

	t.Run("override", func(t *testing.T) {
		t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, "169.254.1.1:61679")
		assert.Equal(t, "http://169.254.1.1:61679/v1/", config.IpamdIntrospectionURL())
	})
}

func TestIpamdIntrospectionAddress(t *testing.T) {
	t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, "")
	assert.Equal(t, "localhost:61679", config.IpamdIntrospectionAddress())
	t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, "127.0.0.1:12345")
	assert.Equal(t, "127.0.0.1:12345", config.IpamdIntrospectionAddress())
}
