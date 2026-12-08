package ipamd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/amazon-vpc-cni-k8s/pkg/ipamd/datastore"

	"github.com/aws/eks-node-monitoring-agent/pkg/config"
)

const (
	EndpointEnis               = "enis"
	EndpointPods               = "pods"
	EndpointNetworkEnvSettings = "networkutils-env-settings"
	EndpointIpamdEnvSettings   = "ipamd-env-settings"
	EndpointEniConfigs         = "eni-configs"
)

func GetEndpoint(endpoint string) (*datastore.ENIInfos, error) {
	client := http.Client{
		Timeout: 5 * time.Second,
	}
	urlPath, err := url.JoinPath(config.IpamdIntrospectionURL(), endpoint)
	if err != nil {
		return nil, err
	}
	resp, err := client.Get(urlPath)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var eniInfos datastore.ENIInfos
	if err := json.Unmarshal(body, &eniInfos); err != nil {
		return nil, err
	}
	return &eniInfos, nil
}
