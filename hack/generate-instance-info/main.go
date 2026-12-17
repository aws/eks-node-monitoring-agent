// Command generate-instance-info queries EC2 DescribeInstanceTypes across all
// opted-in regions and produces a JSONL file of instance type metadata. The
// output is written to internal/pkg/instanceinfo/instance-info.jsonl and is
// intended to be run periodically (e.g. via GitHub Actions) to discover new
// instance types.
//
// To add new fields: add the field to the instanceInfo struct, populate it
// from the EC2 response in collectInstanceInfo(), and update the InstanceInfo
// struct in internal/pkg/instanceinfo/provider.go to match. Zero-value fields
// are omitted from the JSONL output.
//
// Usage:
//
//	go run ./hack/generate-instance-info/...
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// instanceInfo mirrors internal/pkg/instanceinfo.InstanceInfo.
// Add new fields here and in collectInstanceInfo() to extend the
// generated data. Fields with zero values are omitted from the output.
// Only entries where at least one field beyond InstanceType is non-zero
// are written to the JSONL.
type instanceInfo struct {
	InstanceType      string `json:"instanceType"`
	NvidiaGPUCount    uint   `json:"nvidiaGpuCount,omitempty"`
	HostFabricManager bool   `json:"hostFabricManager,omitempty"`
	GPUDirectRDMA     bool   `json:"gpuDirectRDMA,omitempty"`
}

// hostFabricManagerTypes are the instance types whose NVSwitches NVIDIA
// Fabric Manager manages from the instance and whose GPUs report fabric
// state: the 8-GPU HGX systems with Hopper or newer GPUs. EC2 doesn't report
// NVSwitches, so this list is kept by hand; add new HGX instance types here.
// P4d and P4de are not listed because NVML reports fabric state only on
// Hopper and newer. GB200 and GB300 manage their NVSwitches at the rack, not
// from the instance, so they are not listed either.
var hostFabricManagerTypes = map[string]bool{
	"p5.48xlarge":      true,
	"p5e.48xlarge":     true,
	"p5en.48xlarge":    true,
	"p6-b200.48xlarge": true,
	"p6-b300.48xlarge": true,
}

// gpuDirectRDMATypes are the NVIDIA GPU instance types whose EFA supports
// Accelerator Data Transfer, which EC2 calls GPUDirect RDMA on NVIDIA GPU
// instances. EC2 doesn't report this, so this list is kept by hand from the
// "Accelerator Data Transfer (ADT)" column of the EFA supported instance types
// table; add new instance types here. Other EFA instance types, such as g4dn,
// g5, g6, p4d or p5.4xlarge, can't use GPUDirect RDMA.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/efa.html#efa-instance-types
var gpuDirectRDMATypes = map[string]bool{
	"p5.48xlarge":            true,
	"p5e.48xlarge":           true,
	"p5en.48xlarge":          true,
	"p6-b200.48xlarge":       true,
	"p6-b300.48xlarge":       true,
	"p6e-gb200.36xlarge":     true,
	"p7-rubin.48xlarge":      true,
	"p7-verarubin.88xlarge":  true,
	"p7n-verarubin.88xlarge": true,
	"g7.8xlarge":             true,
	"g7.12xlarge":            true,
	"g7.24xlarge":            true,
	"g7.48xlarge":            true,
	"g7e.12xlarge":           true,
	"g7e.24xlarge":           true,
	"g7e.48xlarge":           true,
}

const outputPath = "internal/pkg/instanceinfo/instance-info.jsonl"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	regions, err := getOptedInRegions(ctx, cfg)
	if err != nil {
		return fmt.Errorf("failed to get regions: %w", err)
	}

	fmt.Fprintf(os.Stderr, "scanning %d regions for instance types...\n", len(regions))

	infoByType := make(map[string]instanceInfo)
	for _, region := range regions {
		regionalCfg := cfg.Copy()
		regionalCfg.Region = region

		if err := addInstanceTypes(ctx, regionalCfg, infoByType); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to scan region %s: %v\n", region, err)
			continue
		}
	}

	// Filter to only entries that have meaningful data beyond the instance type name.
	var entries []instanceInfo
	empty := instanceInfo{}
	for _, info := range infoByType {
		// Include if any field besides InstanceType is non-zero.
		check := info
		check.InstanceType = ""
		if check != empty {
			entries = append(entries, info)
		}
	}

	// Sort by instance type for stable output.
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].InstanceType < entries[j].InstanceType
	})

	f, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("failed to create output file: %w", err)
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	for _, entry := range entries {
		if err := enc.Encode(entry); err != nil {
			return fmt.Errorf("failed to encode entry: %w", err)
		}
	}

	fmt.Fprintf(os.Stderr, "wrote %d instance types to %s\n", len(entries), outputPath)
	return nil
}

// collectInstanceInfo extracts relevant fields from an EC2 InstanceTypeInfo.
// Extend this function when adding new fields to instanceInfo.
func collectInstanceInfo(it ec2types.InstanceTypeInfo) instanceInfo {
	info := instanceInfo{
		InstanceType:      string(it.InstanceType),
		HostFabricManager: hostFabricManagerTypes[string(it.InstanceType)],
		GPUDirectRDMA:     gpuDirectRDMATypes[string(it.InstanceType)],
	}

	if it.GpuInfo != nil {
		for _, gpu := range it.GpuInfo.Gpus {
			if gpu.Count != nil && gpu.Manufacturer != nil && *gpu.Manufacturer == "NVIDIA" {
				info.NvidiaGPUCount += uint(*gpu.Count)
			}
		}
	}

	return info
}

func getOptedInRegions(ctx context.Context, cfg aws.Config) ([]string, error) {
	client := ec2.NewFromConfig(cfg)
	resp, err := client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false),
	})
	if err != nil {
		return nil, err
	}

	var regions []string
	for _, r := range resp.Regions {
		if r.RegionName != nil {
			regions = append(regions, *r.RegionName)
		}
	}
	sort.Strings(regions)
	return regions, nil
}

func addInstanceTypes(ctx context.Context, cfg aws.Config, results map[string]instanceInfo) error {
	client := ec2.NewFromConfig(cfg)
	paginator := ec2.NewDescribeInstanceTypesPaginator(client, &ec2.DescribeInstanceTypesInput{})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return err
		}

		for _, it := range page.InstanceTypes {
			instanceType := string(it.InstanceType)
			if _, exists := results[instanceType]; exists {
				continue
			}
			results[instanceType] = collectInstanceInfo(it)
		}
	}
	return nil
}
