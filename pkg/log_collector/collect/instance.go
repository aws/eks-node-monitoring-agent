package collect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/aws"
)

// cloud-init records the instance ID here.
const cloudInitInstanceIDPath = "/var/lib/cloud/data/instance-id"

type Instance struct{}

func (i *Instance) Collect(acc *Accessor) error {
	if acc.cfg.hasAnyTag(TagHybrid) {
		// skip collect for hybrid node as it can not access IMDS
		return nil
	}

	// Use the cloud-init value only if it starts with "i-", the same check
	// eks-log-collector.sh makes. An empty file, or a value from a non-EC2
	// datasource such as "iid-datasource-none", falls back to IMDS.
	path := filepath.Join(acc.cfg.Root, cloudInitInstanceIDPath)
	var fileErr error
	b, err := os.ReadFile(path)
	if err == nil {
		id := strings.TrimSpace(string(b))
		if strings.HasPrefix(id, "i-") {
			return acc.WriteOutput("system/instance-id.txt", []byte(id+"\n"))
		}
		fileErr = fmt.Errorf("%s does not hold an EC2 instance ID: %q", path, id)
	} else {
		fileErr = err
	}
	// fallback to IMDS if the instance FS has no usable instance ID
	bytes, err := aws.GetIMDSMetadata("/instance-id", acc.imds)
	if err != nil {
		return fmt.Errorf("failed to get instance-id metadata: %w (cloud-init: %w)", err, fileErr)
	}
	bytes = append(bytes, '\n')
	return acc.WriteOutput("system/instance-id.txt", bytes)
}
