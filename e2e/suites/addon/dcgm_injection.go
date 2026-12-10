package addon

import (
	"context"
	"errors"
	"testing"

	awshelper "github.com/aws/eks-node-monitoring-agent/e2e/aws"
	k8shelper "github.com/aws/eks-node-monitoring-agent/e2e/k8s"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	appsv1 "k8s.io/api/apps/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"
)

const dcgmInjectionEnvVar = "DCGM_ENABLE_INJECTION_APIS"

func DCGMInjectionDisabled(awsCfg aws.Config) types.Feature {
	eksClient := eks.NewFromConfig(awsCfg, func(o *eks.Options) {
		if endpoint := awshelper.GetEksEndpoint(); endpoint != "" {
			o.BaseEndpoint = &endpoint
		}
	})

	return features.New("DCGMInjectionDisabled").
		Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			clusterName, err := k8shelper.ExtractClusterName(c.KubeContext())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eksClient.DescribeAddon(ctx, &eks.DescribeAddonInput{
				AddonName:   aws.String("eks-node-monitoring-agent"),
				ClusterName: clusterName,
			}); err != nil {
				var nfe *ekstypes.ResourceNotFoundException
				if errors.As(err, &nfe) {
					t.Skip("agent is not installed as an EKS Addon")
				}
				t.Fatal(err)
			}
			return ctx
		}).
		Assess("DcgmServerEnv", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			var ds appsv1.DaemonSet
			if err := c.Client().Resources().Get(ctx, "dcgm-server", metav1.NamespaceSystem, &ds); err != nil {
				if k8serrors.IsNotFound(err) {
					t.Skip("dcgm-server is not deployed")
				}
				t.Fatal(err)
			}
			spec := ds.Spec.Template.Spec
			for _, container := range append(spec.InitContainers, spec.Containers...) {
				for _, env := range container.Env {
					if env.Name == dcgmInjectionEnvVar {
						t.Errorf("dcgm-server container %q sets %s; the add-on must not enable DCGM fault injection", container.Name, dcgmInjectionEnvVar)
					}
				}
			}
			return ctx
		}).
		Feature()
}
