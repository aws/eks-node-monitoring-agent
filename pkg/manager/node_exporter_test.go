package manager_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeEventRecorder struct {
	record.EventRecorder

	events corev1.EventList
}

func (r *fakeEventRecorder) Event(object runtime.Object, eventtype, reason, message string) {
	var involvedObject corev1.ObjectReference
	if ref, ok := object.(*corev1.ObjectReference); ok {
		involvedObject = *ref
	}
	r.events.Items = append(r.events.Items, corev1.Event{
		InvolvedObject: involvedObject,
		Type:           eventtype,
		Reason:         reason,
		Message:        message,
	})
}

func (r *fakeEventRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
	r.events.Items = append(r.events.Items, corev1.Event{
		ObjectMeta: v1.ObjectMeta{Annotations: annotations},
		Type:       eventtype,
		Reason:     reason,
		Message:    fmt.Sprintf(messageFmt, args...),
	})
}

func TestNodeExporter_EventsRecordedImmediately(t *testing.T) {
	ctx := context.TODO()

	fakeClient := fake.NewFakeClient()
	nodeName := "test-node"
	initialNode := corev1.Node{
		ObjectMeta: v1.ObjectMeta{Name: nodeName},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:               corev1.NodeReady,
					Reason:             "Ready",
					Status:             corev1.ConditionTrue,
					Message:            "Hello, world",
					LastHeartbeatTime:  metav1.Now(),
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatalf("failed to create initial node: %v", err)
	}

	var recorder fakeEventRecorder

	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		&recorder,
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			corev1.NodeReady: {
				ReadyReason:  "Ready",
				ReadyMessage: "Test Ready",
			},
		},
	)

	testConditionType := corev1.NodeConditionType("Test")
	testCondition := monitor.Condition{
		Reason:  "TestReason",
		Message: "TestMessage",
	}
	if err := nodeExporter.Info(ctx, testCondition, testConditionType, "test-component"); err != nil {
		t.Fatal(err)
	}
	if err := nodeExporter.Warning(ctx, testCondition, testConditionType, "test-component"); err != nil {
		t.Fatal(err)
	}
	for _, eventType := range []string{corev1.EventTypeNormal, corev1.EventTypeWarning} {
		var found bool
		for _, event := range recorder.events.Items {
			if event.Reason == string(testConditionType) &&
				event.Message == fmt.Sprintf("%s: %s", testCondition.Reason, testCondition.Message) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("failed to verify event %s - %+v was present: %+v", eventType, testCondition, recorder.events)
		}
	}
}

func TestNodeExporter_ConditionReportedAfterTick(t *testing.T) {
	ctx := context.TODO()

	fakeClient := fake.NewFakeClient()
	nodeName := "test-node"
	initialNode := corev1.Node{
		ObjectMeta: v1.ObjectMeta{Name: nodeName},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:               corev1.NodeReady,
					Reason:             "Ready",
					Status:             corev1.ConditionTrue,
					Message:            "Hello, world",
					LastHeartbeatTime:  metav1.Now(),
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatalf("failed to create initial node: %v", err)
	}

	var recorder fakeEventRecorder

	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		&recorder,
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			corev1.NodeReady: {
				ReadyReason:  "Ready",
				ReadyMessage: "Test Ready",
			},
		},
	)

	heartbeatChan := make(chan time.Time)
	reportChan := make(chan time.Time)

	go nodeExporter.RunWithTickers(ctx, heartbeatChan, reportChan)

	monitorCondition := monitor.Condition{
		Reason:  "TestReason",
		Message: "TestMessage",
	}
	conditionType := corev1.NodeConditionType("TestType")
	expectedCondition := corev1.NodeCondition{
		Type:    conditionType,
		Reason:  monitorCondition.Reason,
		Message: monitorCondition.Message,
		Status:  corev1.ConditionFalse,
	}

	if err := nodeExporter.Fatal(ctx, monitorCondition, conditionType); err != nil {
		t.Fatal(err)
	}

	nodeKey := client.ObjectKeyFromObject(&initialNode)

	var node corev1.Node
	if err := fakeClient.Get(ctx, nodeKey, &node); err != nil {
		t.Fatalf("failed to get node: %v", err)
	}
	if nodeHasCondition(node, expectedCondition) {
		t.Fatalf("node condition updated before report tick")
	}

	reportChan <- time.Now()

	if err := wait.PollUntilContextTimeout(ctx, 1*time.Second, 10*time.Second, true, func(ctx context.Context) (done bool, err error) {
		if err := fakeClient.Get(ctx, nodeKey, &node); err != nil {
			return false, fmt.Errorf("failed to get node: %v", err)
		}
		if !nodeHasCondition(node, expectedCondition) {
			t.Logf("node condition not found: %+v: %+v", expectedCondition, node.Status.Conditions)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("failed to verify node condition: %v", err)
	}
}

func nodeHasCondition(node corev1.Node, condition corev1.NodeCondition) bool {
	for _, c := range node.Status.Conditions {
		if isConditionEqual(c, condition) {
			return true
		}
	}
	return false
}

func isConditionEqual(l corev1.NodeCondition, r corev1.NodeCondition) bool {
	// ignore timestamps
	return l.Type == r.Type &&
		l.Status == r.Status &&
		l.Message == r.Message &&
		l.Reason == r.Reason
}

func TestNodeExporter_LastTransitionTimeFlapping(t *testing.T) {
	ctx := context.TODO()
	fakeClient := fake.NewFakeClient()
	nodeName := "test-node"
	initialNode := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:               "AcceleratedHardwareReady",
					Status:             corev1.ConditionTrue,
					Reason:             "Healthy",
					Message:            "All good",
					LastHeartbeatTime:  metav1.Now(),
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatalf("failed to create initial node: %v", err)
	}

	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		record.NewFakeRecorder(100),
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			"AcceleratedHardwareReady": {
				ReadyReason:  "Healthy",
				ReadyMessage: "All good",
			},
		},
	)

	heartbeatChan := make(chan time.Time)
	reportChan := make(chan time.Time)
	go nodeExporter.RunWithTickers(ctx, heartbeatChan, reportChan)

	conditionType := corev1.NodeConditionType("AcceleratedHardwareReady")

	// 1. Report first fatal error
	err1 := monitor.Condition{
		Reason:   "ErrorA",
		Message:  "MessageA",
		Severity: monitor.SeverityFatal,
	}
	if err := nodeExporter.Fatal(ctx, err1, conditionType); err != nil {
		t.Fatal(err)
	}

	// Capture the transition time
	reportChan <- time.Now()

	// Wait a bit for the report to process
	time.Sleep(time.Millisecond * 100)

	var node corev1.Node
	if err := fakeClient.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		t.Fatal(err)
	}

	var ltt1 time.Time
	for _, c := range node.Status.Conditions {
		if c.Type == conditionType {
			ltt1 = c.LastTransitionTime.Time
			break
		}
	}
	if ltt1.IsZero() {
		t.Fatal("LastTransitionTime not set")
	}
	t.Logf("LTT1: %v", ltt1)

	// Wait a bit to ensure 'now' changes (metav1.Now() has 1-second resolution)
	time.Sleep(time.Millisecond * 1100)

	// 2. Report second fatal error with different message
	err2 := monitor.Condition{
		Reason:   "ErrorB",
		Message:  "MessageB",
		Severity: monitor.SeverityFatal,
	}
	if err := nodeExporter.Fatal(ctx, err2, conditionType); err != nil {
		t.Fatal(err)
	}

	reportChan <- time.Now()
	time.Sleep(time.Millisecond * 200)

	if err := fakeClient.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		t.Fatal(err)
	}

	var ltt2 time.Time
	for _, c := range node.Status.Conditions {
		if c.Type == conditionType {
			ltt2 = c.LastTransitionTime.Time
			break
		}
	}
	t.Logf("LTT2: %v", ltt2)

	if ltt2.After(ltt1) {
		t.Errorf("LastTransitionTime flapped! It should have been preserved because status didn't change from False. ltt1: %v, ltt2: %v", ltt1, ltt2)
	}
	if !ltt2.Equal(ltt1) {
		t.Errorf("LastTransitionTime changed! It should have been identical. ltt1: %v, ltt2: %v", ltt1, ltt2)
	}

	// Verify the message was still updated to the latest one
	var latestMessage string
	for _, c := range node.Status.Conditions {
		if c.Type == conditionType {
			latestMessage = c.Message
			break
		}
	}
	if latestMessage != "MessageA; MessageB" {
		t.Errorf("Message was not updated to latest or aggregated. expected: MessageA; MessageB, got: %s", latestMessage)
	}

	// 3. Report same error again - should not duplicate in message
	if err := nodeExporter.Fatal(ctx, err1, conditionType); err != nil {
		t.Fatal(err)
	}
	reportChan <- time.Now()
	time.Sleep(time.Millisecond * 200)

	if err := fakeClient.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		t.Fatal(err)
	}

	for _, c := range node.Status.Conditions {
		if c.Type == conditionType {
			latestMessage = c.Message
			break
		}
	}
	// It should still be "MessageA; MessageB" because MessageA is already contained in it.
	if latestMessage != "MessageA; MessageB" {
		t.Errorf("Message was incorrectly updated with duplicates or cleared. expected: MessageA; MessageB, got: %s", latestMessage)
	}
}

func TestNodeExporter_ResolveRestoresReadyState(t *testing.T) {
	ctx := context.TODO()
	fakeClient := fake.NewFakeClient()
	initialNode := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatal(err)
	}

	var recorder fakeEventRecorder
	conditionType := corev1.NodeConditionType("NetworkingReady")
	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		&recorder,
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			conditionType: {ReadyReason: "NetworkingIsReady", ReadyMessage: "Monitoring is active"},
		},
	)

	failing := monitor.Condition{Reason: "IPAMDNotRunning", Message: "IPAMD is down", Severity: monitor.SeverityFatal}
	if err := nodeExporter.Fatal(ctx, failing, conditionType); err != nil {
		t.Fatal(err)
	}

	// Resolving an unrelated reason must not recover the condition.
	recovered, err := nodeExporter.Resolve(ctx, monitor.Condition{Reason: "SomethingElse"}, conditionType, "test-component")
	if err != nil {
		t.Fatal(err)
	}
	if recovered {
		t.Fatal("resolving an untracked reason must not report recovery while another reason is failing")
	}

	// Resolving the failing reason restores the ready state.
	recovered, err = nodeExporter.Resolve(ctx, monitor.Condition{Reason: "IPAMDNotRunning"}, conditionType, "test-component")
	if err != nil {
		t.Fatal(err)
	}
	if !recovered {
		t.Fatal("expected recovery after resolving the only failing reason")
	}

	heartbeatChan := make(chan time.Time)
	reportChan := make(chan time.Time)
	go nodeExporter.RunWithTickers(ctx, heartbeatChan, reportChan)
	reportChan <- time.Now()

	expected := corev1.NodeCondition{
		Type:    conditionType,
		Status:  corev1.ConditionTrue,
		Reason:  "NetworkingIsReady",
		Message: "Monitoring is active",
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		var node corev1.Node
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(&initialNode), &node); err != nil {
			return false, err
		}
		return nodeHasCondition(node, expected), nil
	}); err != nil {
		t.Fatalf("condition did not return to ready state: %v", err)
	}

	// A recovery event should have been recorded for auditability.
	var foundEvent bool
	for _, event := range recorder.events.Items {
		if event.Type == corev1.EventTypeNormal && strings.Contains(event.Message, "IPAMDNotRunning") && strings.Contains(event.Message, "resolved") {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Errorf("expected a recovery event, got %+v", recorder.events.Items)
	}
}

func TestNodeExporter_ResolveKeepsConditionFalseWhileOtherReasonsRemain(t *testing.T) {
	ctx := context.TODO()
	fakeClient := fake.NewFakeClient()
	initialNode := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatal(err)
	}

	conditionType := corev1.NodeConditionType("NetworkingReady")
	var recorder fakeEventRecorder
	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		&recorder,
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			conditionType: {ReadyReason: "NetworkingIsReady", ReadyMessage: "Monitoring is active"},
		},
	)

	if err := nodeExporter.Fatal(ctx, monitor.Condition{Reason: "ErrorA", Message: "MessageA"}, conditionType); err != nil {
		t.Fatal(err)
	}
	if err := nodeExporter.Fatal(ctx, monitor.Condition{Reason: "ErrorB", Message: "MessageB"}, conditionType); err != nil {
		t.Fatal(err)
	}

	recovered, err := nodeExporter.Resolve(ctx, monitor.Condition{Reason: "ErrorA"}, conditionType, "test-component")
	if err != nil {
		t.Fatal(err)
	}
	if recovered {
		t.Fatal("condition must not recover while ErrorB is still failing")
	}

	// The event must name what is still reported, so it does not read as a
	// recovery of the whole condition.
	wantEvent := "ErrorA: resolved, NetworkingReady still reports ErrorB"
	var foundEvent bool
	for _, event := range recorder.events.Items {
		if event.Type == corev1.EventTypeNormal && event.Reason == string(conditionType) && event.Message == wantEvent {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Errorf("expected event %q, got %+v", wantEvent, recorder.events.Items)
	}

	heartbeatChan := make(chan time.Time)
	reportChan := make(chan time.Time)
	go nodeExporter.RunWithTickers(ctx, heartbeatChan, reportChan)
	reportChan <- time.Now()

	// The condition stays False, attributed to the remaining reason only.
	expected := corev1.NodeCondition{
		Type:    conditionType,
		Status:  corev1.ConditionFalse,
		Reason:  "ErrorB",
		Message: "MessageB",
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		var node corev1.Node
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(&initialNode), &node); err != nil {
			return false, err
		}
		return nodeHasCondition(node, expected), nil
	}); err != nil {
		t.Fatalf("condition should remain False with only the remaining reason: %v", err)
	}
}

func TestNodeExporter_ReasonFollowsMostRecentReport(t *testing.T) {
	ctx := context.TODO()
	fakeClient := fake.NewFakeClient()
	initialNode := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatal(err)
	}

	conditionType := corev1.NodeConditionType("NetworkingReady")
	nodeExporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		record.NewFakeRecorder(100),
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			conditionType: {ReadyReason: "NetworkingIsReady", ReadyMessage: "Monitoring is active"},
		},
	)
	reportChan := make(chan time.Time)
	go nodeExporter.RunWithTickers(ctx, make(chan time.Time), reportChan)

	fatal := func(reason, message string) {
		t.Helper()
		if err := nodeExporter.Fatal(ctx, monitor.Condition{Reason: reason, Message: message}, conditionType); err != nil {
			t.Fatal(err)
		}
	}
	expectCondition := func(reason, message string) {
		t.Helper()
		reportChan <- time.Now()
		expected := corev1.NodeCondition{Type: conditionType, Status: corev1.ConditionFalse, Reason: reason, Message: message}
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			var node corev1.Node
			if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(&initialNode), &node); err != nil {
				return false, err
			}
			return nodeHasCondition(node, expected), nil
		}); err != nil {
			t.Fatalf("expected reason %q and message %q: %v", reason, message, err)
		}
	}

	fatal("ErrorA", "MessageA")
	fatal("ErrorB", "MessageB")
	expectCondition("ErrorB", "MessageA; MessageB")

	// A re-fire of the earlier reason makes it the condition reason again,
	// while messages keep their arrival order.
	fatal("ErrorA", "MessageA2")
	expectCondition("ErrorA", "MessageA2; MessageB")
}

func TestNodeExporter_EventsReferenceNodeUID(t *testing.T) {
	for _, tc := range []struct {
		name string
		node *corev1.Node
		want types.UID
	}{
		{"name only", &corev1.Node{ObjectMeta: v1.ObjectMeta{Name: "test-node"}}, "test-node"},
		{"with uid", &corev1.Node{ObjectMeta: v1.ObjectMeta{Name: "test-node", UID: "a8eff46f"}}, "a8eff46f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var recorder fakeEventRecorder
			exporter := manager.NewNodeExporter(tc.node, fake.NewFakeClient(), &recorder, map[corev1.NodeConditionType]manager.NodeConditionConfig{})
			if err := exporter.Warning(context.TODO(), monitor.Condition{Reason: "Test"}, corev1.NodeReady); err != nil {
				t.Fatal(err)
			}
			if len(recorder.events.Items) != 1 {
				t.Fatalf("got %d events, want 1", len(recorder.events.Items))
			}
			if got := recorder.events.Items[0].InvolvedObject.UID; got != tc.want {
				t.Errorf("UID = %q, want %q", got, tc.want)
			}
		})
	}
}

const captureConditionType = corev1.NodeConditionType("NetworkingReady")

// newCaptureExporter builds a node exporter wired to a capture channel of the
// given buffer, for exercising the healthy-to-failing capture trigger.
func newCaptureExporter(t *testing.T, buffer int) (manager.Exporter, chan manager.CaptureRequest) {
	t.Helper()
	ctx := context.TODO()
	fakeClient := fake.NewFakeClient()
	initialNode := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	if err := fakeClient.Create(ctx, &initialNode); err != nil {
		t.Fatalf("failed to create initial node: %v", err)
	}
	exporter := manager.NewNodeExporter(
		&initialNode,
		fakeClient,
		record.NewFakeRecorder(100),
		map[corev1.NodeConditionType]manager.NodeConditionConfig{
			captureConditionType: {ReadyReason: "NetworkingIsReady", ReadyMessage: "Monitoring is active"},
		},
	)
	ch := make(chan manager.CaptureRequest, buffer)
	exporter.SetCaptureChannel(ch)
	return exporter, ch
}

func TestNodeExporter_CaptureRequestedOnFirstFatal(t *testing.T) {
	ctx := context.TODO()
	exporter, ch := newCaptureExporter(t, 1)

	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "link down"}, captureConditionType); err != nil {
		t.Fatal(err)
	}

	select {
	case req := <-ch:
		if req.Condition != captureConditionType || req.Reason != "Down" || req.Message != "link down" {
			t.Errorf("unexpected request: %+v", req)
		}
		if req.At.IsZero() {
			t.Error("request At must be non-zero")
		}
	default:
		t.Fatal("expected a capture request on the first Fatal")
	}
}

func TestNodeExporter_NoSecondRequestForSameReasonWhileFalse(t *testing.T) {
	ctx := context.TODO()
	exporter, ch := newCaptureExporter(t, 4)

	fatal := monitor.Condition{Reason: "Down", Message: "link down"}
	if err := exporter.Fatal(ctx, fatal, captureConditionType); err != nil {
		t.Fatal(err)
	}
	<-ch // drain the first request
	if err := exporter.Fatal(ctx, fatal, captureConditionType); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-ch:
		t.Errorf("did not expect a second request for the same reason while already False: %+v", req)
	default:
	}
}

func TestNodeExporter_NoRequestForNewReasonWhileAlreadyFalse(t *testing.T) {
	ctx := context.TODO()
	exporter, ch := newCaptureExporter(t, 4)

	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "a"}, captureConditionType); err != nil {
		t.Fatal(err)
	}
	<-ch // drain the first request
	// A different reason on a condition that is already False is a known
	// limitation: the condition does not transition, so no request is sent.
	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "AlsoDown", Message: "b"}, captureConditionType); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-ch:
		t.Errorf("did not expect a request for a new reason while already False: %+v", req)
	default:
	}
}

func TestNodeExporter_NewRequestAfterResolveThenFatal(t *testing.T) {
	ctx := context.TODO()
	exporter, ch := newCaptureExporter(t, 4)

	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "a"}, captureConditionType); err != nil {
		t.Fatal(err)
	}
	if _, err := exporter.Resolve(ctx, monitor.Condition{Reason: "Down"}, captureConditionType); err != nil {
		t.Fatal(err)
	}
	// After recovery the condition is True again, so a new failure is a fresh
	// transition and must request another capture.
	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "a again"}, captureConditionType); err != nil {
		t.Fatal(err)
	}

	count := 0
	for {
		select {
		case <-ch:
			count++
			continue
		default:
		}
		break
	}
	if count != 2 {
		t.Errorf("expected 2 capture requests (initial + after resolve), got %d", count)
	}
}

func TestNodeExporter_FatalDoesNotBlockOnFullChannel(t *testing.T) {
	ctx := context.TODO()
	// Buffer of 1: the first transition fills it, and a later transition must
	// not block when the buffer is full.
	exporter, ch := newCaptureExporter(t, 1)

	if err := exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "a"}, captureConditionType); err != nil {
		t.Fatal(err)
	}
	// Channel now full (not drained). Resolve then Fatal again to force a new
	// transition whose send would block if it were not non-blocking.
	if _, err := exporter.Resolve(ctx, monitor.Condition{Reason: "Down"}, captureConditionType); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- exporter.Fatal(ctx, monitor.Condition{Reason: "Down", Message: "b"}, captureConditionType)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Fatal blocked on a full capture channel")
	}
	_ = ch
}
