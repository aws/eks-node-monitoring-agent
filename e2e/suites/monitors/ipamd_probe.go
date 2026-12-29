package monitors

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/pkg/types"

	nodeconditions "github.com/aws/eks-node-monitoring-agent/pkg/conditions"
)

const (
	agentNamespace = "kube-system"
	agentLabel     = "app.kubernetes.io/name=eks-node-monitoring-agent"
	agentContainer = "eks-node-monitoring-agent"
	// ipamdProbeGrace is the probe's startup grace period, during which ipamd
	// may still be starting.
	ipamdProbeGrace = 5 * time.Minute
	// ipamdProbeWindow covers four 30s checks.
	ipamdProbeWindow = 2 * time.Minute
)

// IPAMDProbe checks that the ipamd probe finds ipamd on every node running
// the VPC CNI, so a VPC CNI release that moves ipamd's health endpoint fails
// here instead of raising IPAMDNotRunning on customer nodes.
func IPAMDProbe() types.Feature {
	return features.New("IPAMDProbe").
		WithLabel("type", "probe").
		Assess("ipamd probe is healthy on VPC CNI nodes", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(err)
			}
			var awsNode corev1.PodList
			if err := cfg.Client().Resources(agentNamespace).List(ctx, &awsNode, resources.WithLabelSelector("k8s-app=aws-node")); err != nil {
				t.Fatal(err)
			}
			vpcCNINodes := map[string]bool{}
			for _, pod := range awsNode.Items {
				if pod.Status.Phase == corev1.PodRunning {
					vpcCNINodes[pod.Spec.NodeName] = true
				}
			}
			if len(vpcCNINodes) == 0 {
				t.Skip("no node runs the VPC CNI")
			}

			var agents corev1.PodList
			if err := cfg.Client().Resources(agentNamespace).List(ctx, &agents, resources.WithLabelSelector(agentLabel)); err != nil {
				t.Fatal(err)
			}
			checked := 0
			for _, agent := range agents.Items {
				if !vpcCNINodes[agent.Spec.NodeName] {
					continue
				}
				checked++
				if err := waitPastGrace(ctx, agent); err != nil {
					t.Fatal(err)
				}
				started, err := agentLogHas(ctx, client, agent, nil, "starting probe")
				switch {
				case err != nil:
					t.Fatal(err)
				case !started && !AgentInstalledBySuite:
					t.Skipf("agent %s has no ipamd probe; it predates the probe or runs outside this tree", agent.Name)
				case !started:
					t.Errorf("agent %s did not start the ipamd probe", agent.Name)
				}
				since := int64(ipamdProbeWindow.Seconds())
				failing, err := agentLogHas(ctx, client, agent, &since, "failing")
				if err != nil {
					t.Fatal(err)
				}
				if failing {
					t.Errorf("the ipamd probe on node %s failed in the last %s", agent.Spec.NodeName, ipamdProbeWindow)
				}
				var node corev1.Node
				if err := cfg.Client().Resources().Get(ctx, agent.Spec.NodeName, "", &node); err != nil {
					t.Fatal(err)
				}
				if c := GetNodeStatusCondition(&node, func(c corev1.NodeCondition) bool {
					return c.Type == nodeconditions.NetworkingReady && c.Reason == "IPAMDNotRunning"
				}); c != nil {
					t.Errorf("node %s reports %s: %s", node.Name, c.Reason, c.Message)
				}
			}
			if checked != len(vpcCNINodes) {
				t.Errorf("found the agent on %d of the %d VPC CNI nodes", checked, len(vpcCNINodes))
			}
			return ctx
		}).
		Feature()
}

// waitPastGrace waits until the agent has run for the probe's grace period
// plus the window the logs are checked over.
func waitPastGrace(ctx context.Context, agent corev1.Pod) error {
	for _, status := range agent.Status.ContainerStatuses {
		if status.Name != agentContainer {
			continue
		}
		if status.State.Running == nil {
			return fmt.Errorf("agent %s is not running", agent.Name)
		}
		remaining := time.Until(status.State.Running.StartedAt.Add(ipamdProbeGrace + ipamdProbeWindow))
		if remaining <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(remaining):
			return nil
		}
	}
	return fmt.Errorf("agent %s has no %s container", agent.Name, agentContainer)
}

// agentLogHas reports whether an ipamd probe log line from the agent contains
// msg.
func agentLogHas(ctx context.Context, client kubernetes.Interface, agent corev1.Pod, sinceSeconds *int64, msg string) (bool, error) {
	stream, err := client.CoreV1().Pods(agent.Namespace).GetLogs(agent.Name, &corev1.PodLogOptions{
		Container:    agentContainer,
		SinceSeconds: sinceSeconds,
	}).Stream(ctx)
	if err != nil {
		return false, fmt.Errorf("reading logs of %s: %w", agent.Name, err)
	}
	defer stream.Close()
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, `"probe":"ipamd"`) && strings.Contains(line, msg) {
			return true, nil
		}
	}
	return false, scanner.Err()
}
