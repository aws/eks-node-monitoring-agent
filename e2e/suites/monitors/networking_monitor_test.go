package monitors

import (
	"testing"
	"time"

	nodeconditions "github.com/aws/eks-node-monitoring-agent/pkg/conditions"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testNode(name string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func allowanceEvent(node, reason string, at time.Time) corev1.Event {
	return corev1.Event{
		InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: node},
		Reason:         string(nodeconditions.NetworkingReady),
		Message:        reason + ": linklocal_allowance_exceeded increased on interface \"ens5\" from 1 to 2",
		LastTimestamp:  metav1.NewTime(at),
	}
}

func TestPickLinkLocalNode(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	nodes := []corev1.Node{testNode("a"), testNode("b"), testNode("c")}

	cases := []struct {
		name       string
		events     []corev1.Event
		wantNode   string
		wantRemain time.Duration
	}{
		{
			name:     "no history keeps the first node",
			wantNode: "a",
		},
		{
			// the agent suppresses every allowance Warning on an interface for
			// 30m after one is sent, so a recent one on node a hides the
			// LinkLocalExceeded event the test waits for.
			name:     "skips a node with a recent allowance Warning",
			events:   []corev1.Event{allowanceEvent("a", "LinkLocalExceeded", now.Add(-5*time.Minute))},
			wantNode: "b",
		},
		{
			name:     "any allowance reason counts",
			events:   []corev1.Event{allowanceEvent("a", "PPSExceeded", now.Add(-5*time.Minute))},
			wantNode: "b",
		},
		{
			name:     "a Warning older than the window doesn't count",
			events:   []corev1.Event{allowanceEvent("a", "LinkLocalExceeded", now.Add(-31*time.Minute))},
			wantNode: "a",
		},
		{
			name: "other NetworkingReady reasons don't count",
			events: []corev1.Event{{
				InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: "a"},
				Reason:         string(nodeconditions.NetworkingReady),
				Message:        "IPAMDNotReady: ipamd is not ready",
				LastTimestamp:  metav1.NewTime(now.Add(-time.Minute)),
			}},
			wantNode: "a",
		},
		{
			name: "every node suppressed picks the one whose window ends first",
			events: []corev1.Event{
				allowanceEvent("a", "LinkLocalExceeded", now.Add(-5*time.Minute)),
				allowanceEvent("b", "PPSExceeded", now.Add(-20*time.Minute)),
				allowanceEvent("c", "ConntrackExceeded", now.Add(-10*time.Minute)),
			},
			wantNode:   "b",
			wantRemain: 10 * time.Minute,
		},
		{
			name: "the latest Warning on a node sets its window",
			events: []corev1.Event{
				allowanceEvent("a", "LinkLocalExceeded", now.Add(-25*time.Minute)),
				allowanceEvent("a", "BandwidthInExceeded", now.Add(-2*time.Minute)),
				allowanceEvent("b", "LinkLocalExceeded", now.Add(-10*time.Minute)),
				allowanceEvent("c", "LinkLocalExceeded", now.Add(-10*time.Minute)),
			},
			wantNode:   "b",
			wantRemain: 20 * time.Minute,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node, remain := pickLinkLocalNode(nodes, tc.events, now)
			if node == nil || node.Name != tc.wantNode {
				t.Fatalf("picked %v, want %q", node, tc.wantNode)
			}
			if remain != tc.wantRemain {
				t.Errorf("remaining window = %s, want %s", remain, tc.wantRemain)
			}
		})
	}
}
