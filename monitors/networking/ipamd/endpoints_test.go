package ipamd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/amazon-vpc-cni-k8s/pkg/ipamd/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/pkg/config"
)

func TestGetEndpointUsesOverride(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		json.NewEncoder(w).Encode(datastore.ENIInfos{})
	}))
	defer server.Close()

	// server URL is http://host:port, the env override takes host:port only
	t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, strings.TrimPrefix(server.URL, "http://"))

	_, err := GetEndpoint(EndpointEnis)
	require.NoError(t, err)
	assert.Equal(t, "/v1/enis", gotPath)
}
