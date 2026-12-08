package manager

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/tools/reference"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// reportInterval is the interval at which the local state is applied to the node.
	// This ensures that changes to multiple managed conditions within this time period are reported in a single API call.
	reportInterval = 15 * time.Second

	// heartbeatInterval is the interval at which managed condition heartbeat times are updated.
	heartbeatInterval = 5 * time.Minute
)

var _ Exporter = (*nodeExporter)(nil)

// NodeConditionConfig holds the ready state configuration for a node condition
type NodeConditionConfig struct {
	ReadyReason  string
	ReadyMessage string
}

// CaptureRequest is emitted on a healthy-to-failing condition transition so
// automatic log capture can react. It names the condition and the failure.
type CaptureRequest struct {
	Condition corev1.NodeConditionType
	Reason    string
	Message   string
	At        time.Time
}

// NewNodeExporter creates a new node exporter that updates Kubernetes node conditions
func NewNodeExporter(
	node *corev1.Node,
	kubeClient client.Client,
	recorder record.EventRecorder,
	managedConditionConfigs map[corev1.NodeConditionType]NodeConditionConfig,
) *nodeExporter {
	return &nodeExporter{
		nodeRef:                makeNodeReference(node),
		nodeKey:                client.ObjectKeyFromObject(node),
		kubeClient:             kubeClient,
		recorder:               recorder,
		limiter:                newEventLimiter(),
		managedConditions:      initializeManagedConditions(managedConditionConfigs),
		managedConditionsDirty: true,
		conditionConfigs:       managedConditionConfigs,
		fatalEntries:           make(map[corev1.NodeConditionType][]fatalEntry),
	}
}

// makeNodeReference returns an ObjectReference for the specified node that can be (re)used for event recordings.
func makeNodeReference(node *corev1.Node) *corev1.ObjectReference {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(fmt.Errorf("failed to add core v1 types to scheme: %v", err))
	}
	ref, err := reference.GetReference(scheme, node)
	if err != nil {
		panic(fmt.Errorf("failed to construct node reference: %v", err))
	}
	// remove the resource version, it's not useful to us
	ref.ResourceVersion = ""
	// kubectl describe node matches events by UID, falling back to the node name like kubelet
	if ref.UID == "" {
		ref.UID = types.UID(node.Name)
	}
	return ref
}

func initializeManagedConditions(conditionConfigs map[corev1.NodeConditionType]NodeConditionConfig) map[corev1.NodeConditionType]corev1.NodeCondition {
	managedConditions := make(map[corev1.NodeConditionType]corev1.NodeCondition)
	now := metav1.Now()
	for conditionType, conditionConfig := range conditionConfigs {
		managedConditions[conditionType] = corev1.NodeCondition{
			Type:               conditionType,
			Status:             corev1.ConditionTrue,
			Reason:             conditionConfig.ReadyReason,
			Message:            conditionConfig.ReadyMessage,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
		}
	}
	return managedConditions
}

// nodeExporter implements monitor.Exporter by exposing conditions onto the k8s node resource
type nodeExporter struct {
	kubeClient client.Client
	recorder   record.EventRecorder
	limiter    *eventLimiter
	nodeRef    *corev1.ObjectReference
	nodeKey    client.ObjectKey

	managedConditions      map[corev1.NodeConditionType]corev1.NodeCondition
	managedConditionsDirty bool
	managedConditionsLock  sync.Mutex

	// conditionConfigs holds the ready-state configuration used to restore a
	// condition once all of its fatal reasons have been resolved.
	conditionConfigs map[corev1.NodeConditionType]NodeConditionConfig
	// fatalEntries tracks the unresolved fatal reasons per condition type in
	// arrival order, so that resolving one reason does not clear a condition
	// that is still failing for another.
	fatalEntries map[corev1.NodeConditionType][]fatalEntry
	// reportSeq increases on every Fatal call and stamps the entry it
	// touches, so the condition reason can follow the most recent report
	// while messages keep their arrival order.
	reportSeq uint64

	// Nil means capture is off. Guarded by managedConditionsLock. Sends are
	// non-blocking: Fatal holds the lock and must never block on a slow or
	// full consumer, so condition reporting is never stalled.
	captureCh chan<- CaptureRequest
}

// SetCaptureChannel sets the capture request channel; nil disables capture.
func (e *nodeExporter) SetCaptureChannel(ch chan<- CaptureRequest) {
	// Guarded by the same lock Fatal reads captureCh under, so publishing the
	// channel can't race a concurrent Fatal.
	e.managedConditionsLock.Lock()
	defer e.managedConditionsLock.Unlock()
	e.captureCh = ch
}

// fatalEntry is one unresolved fatal reason, its latest message, and the
// sequence number of its most recent report.
type fatalEntry struct {
	reason   string
	message  string
	reported uint64
}

// componentAnnotation carries the owning component on every event NMA
// records. It exists for consumer filtering and for the custom aggregation
// key; it is deliberately not the budget-enforcement key (see eventLimiter).
const componentAnnotation = "eks.amazonaws.com/component"

// Info records an event for the specified condition, subject to the
// component's event budget. The event reason and message shape are
// load-bearing (asserted by the E2E suite and filtered on by consumers) and
// must not change; the component travels as an annotation.
func (e *nodeExporter) Info(ctx context.Context, c monitor.Condition, conditionType corev1.NodeConditionType, component string) error {
	e.recordEvent(component, corev1.EventTypeNormal, string(conditionType), fmt.Sprintf("%s: %s", c.Reason, c.Message))
	return nil
}

// Warning records an event for the specified condition, subject to the
// component's event budget.
func (e *nodeExporter) Warning(ctx context.Context, c monitor.Condition, conditionType corev1.NodeConditionType, component string) error {
	e.recordEvent(component, corev1.EventTypeWarning, string(conditionType), fmt.Sprintf("%s: %s", c.Reason, c.Message))
	return nil
}

// recordEvent applies the per-component budget and the derived node ceiling,
// then records the event with the component annotation attached.
func (e *nodeExporter) recordEvent(component, eventType, reason, message string) {
	if !e.limiter.allow(component, eventType) {
		return
	}
	e.recorder.AnnotatedEventf(e.nodeRef, map[string]string{componentAnnotation: component}, eventType, reason, "%s", message)
}

// Fatal updates the local state for the specified managed condition.
// The condition will be reported in the Node.Status.Conditions periodically.
// Each distinct Reason is tracked until it is resolved via Resolve; messages
// from all unresolved reasons are aggregated into the condition message in
// arrival order, and the condition reason is the most recently reported one.
func (e *nodeExporter) Fatal(ctx context.Context, monitorCondition monitor.Condition, conditionType corev1.NodeConditionType) error {
	e.managedConditionsLock.Lock()
	defer e.managedConditionsLock.Unlock()

	// Read prior status before rebuildFatalCondition flips it to False, to
	// tell a fresh failure from one that was already failing.
	old, ok := e.managedConditions[conditionType]
	wasNotFalse := !ok || old.Status != corev1.ConditionFalse

	e.reportSeq++
	entries := e.fatalEntries[conditionType]
	updated := false
	for i := range entries {
		if entries[i].reason == monitorCondition.Reason {
			entries[i].message = monitorCondition.Message
			entries[i].reported = e.reportSeq
			updated = true
			break
		}
	}
	if !updated {
		entries = append(entries, fatalEntry{reason: monitorCondition.Reason, message: monitorCondition.Message, reported: e.reportSeq})
	}
	e.fatalEntries[conditionType] = entries

	e.rebuildFatalCondition(conditionType)

	// Only on the healthy -> failing edge. Non-blocking: a full queue drops
	// the request rather than stall condition reporting under the held lock.
	if wasNotFalse && e.captureCh != nil {
		select {
		case e.captureCh <- CaptureRequest{
			Condition: conditionType,
			Reason:    monitorCondition.Reason,
			Message:   monitorCondition.Message,
			At:        time.Now(),
		}:
		default:
		}
	}
	return nil
}

// Resolve clears a previously reported fatal reason for the condition type.
// When the last reason is cleared, the condition is restored to its healthy
// ready state. It returns true when the condition is healthy after the
// resolution. Resolving a reason that was never reported is a no-op.
func (e *nodeExporter) Resolve(ctx context.Context, monitorCondition monitor.Condition, conditionType corev1.NodeConditionType, component string) (bool, error) {
	e.managedConditionsLock.Lock()
	defer e.managedConditionsLock.Unlock()

	entries := e.fatalEntries[conditionType]
	removed := false
	for i := range entries {
		if entries[i].reason == monitorCondition.Reason {
			entries = append(entries[:i], entries[i+1:]...)
			removed = true
			break
		}
	}
	if !removed {
		return len(entries) == 0, nil
	}
	e.fatalEntries[conditionType] = entries

	if len(entries) > 0 {
		// Other reasons are still failing; rebuild the condition without the
		// resolved reason, and name the remaining reasons in the event so it
		// does not read as a recovery of the whole condition.
		remaining := make([]string, 0, len(entries))
		for _, entry := range entries {
			remaining = append(remaining, entry.reason)
		}
		e.recordEvent(component, corev1.EventTypeNormal, string(conditionType),
			fmt.Sprintf("%s: resolved, %s still reports %s", monitorCondition.Reason, conditionType, strings.Join(remaining, ", ")))
		e.rebuildFatalCondition(conditionType)
		return false, nil
	}

	e.recordEvent(component, corev1.EventTypeNormal, string(conditionType),
		fmt.Sprintf("%s: the previously reported issue has been resolved", monitorCondition.Reason))

	// No fatal reasons remain: restore the ready state.
	now := metav1.Now()
	readyCondition := corev1.NodeCondition{
		Type:               conditionType,
		Status:             corev1.ConditionTrue,
		Reason:             "Resolved",
		Message:            "The previously reported issues have been resolved",
		LastHeartbeatTime:  now,
		LastTransitionTime: now,
	}
	if config, ok := e.conditionConfigs[conditionType]; ok {
		readyCondition.Reason = config.ReadyReason
		readyCondition.Message = config.ReadyMessage
	}
	if oldCondition, ok := e.managedConditions[conditionType]; ok && oldCondition.Status == readyCondition.Status {
		readyCondition.LastTransitionTime = oldCondition.LastTransitionTime
	}
	e.managedConditions[conditionType] = readyCondition
	e.managedConditionsDirty = true
	return true, nil
}

// rebuildFatalCondition recomputes the managed condition for the type from
// the tracked fatal entries: the reason is the most recently reported entry,
// and messages are aggregated in arrival order. The caller must hold
// managedConditionsLock and ensure at least one entry exists.
func (e *nodeExporter) rebuildFatalCondition(conditionType corev1.NodeConditionType) {
	entries := e.fatalEntries[conditionType]
	now := metav1.Now()

	latest := entries[0]
	for _, entry := range entries[1:] {
		if entry.reported > latest.reported {
			latest = entry
		}
	}

	// Aggregate distinct messages in arrival order.
	var messages []string
	for _, entry := range entries {
		duplicate := false
		for _, m := range messages {
			if m == entry.message {
				duplicate = true
				break
			}
		}
		if !duplicate && entry.message != "" {
			messages = append(messages, entry.message)
		}
	}

	newCondition := corev1.NodeCondition{
		Type:               conditionType,
		Reason:             latest.reason,
		Message:            strings.Join(messages, "; "),
		Status:             corev1.ConditionFalse,
		LastTransitionTime: now,
		LastHeartbeatTime:  now,
	}
	if oldCondition, ok := e.managedConditions[conditionType]; ok && oldCondition.Status == newCondition.Status {
		// if the status has not changed, use the old transition time
		newCondition.LastTransitionTime = oldCondition.LastTransitionTime
	}
	e.managedConditions[conditionType] = newCondition
	e.managedConditionsDirty = true
}

// Run starts the node exporter's background tasks
func (e *nodeExporter) Run(ctx context.Context) {
	heartbeatTicker := time.NewTicker(heartbeatInterval)
	defer heartbeatTicker.Stop()
	reportTicker := time.NewTicker(reportInterval)
	defer reportTicker.Stop()
	e.RunWithTickers(ctx, heartbeatTicker.C, reportTicker.C)
}

// RunWithTickers is a long-running loop that wakes up for heartbeat or report ticks, and terminates when the context is done.
// The ticker channels are exposed directly for testing.
func (e *nodeExporter) RunWithTickers(ctx context.Context, heartbeatTicker <-chan time.Time, reportTicker <-chan time.Time) {
	log.FromContext(ctx).Info("starting node exporter")
	for {
		select {
		case <-heartbeatTicker:
			e.updateHeartbeatTimes()
		case <-reportTicker:
			if err := e.reportManagedConditions(ctx); err != nil {
				log.FromContext(ctx).Error(err, "failed to report managed conditions")
			}
		case <-ctx.Done():
			return
		}
	}
}

// updateHeartbeatTimes sets the managed condition heartbeat times to the current time, and marks the local state as dirty.
// This causes all managed conditions to be reported the next time reportManagedConditions is called.
func (e *nodeExporter) updateHeartbeatTimes() {
	e.managedConditionsLock.Lock()
	defer e.managedConditionsLock.Unlock()
	now := metav1.Now()
	for condType := range e.managedConditions {
		cond := e.managedConditions[condType]
		cond.LastHeartbeatTime = now
		e.managedConditions[condType] = cond
	}
	e.managedConditionsDirty = true
}

// reportManagedConditions applies the managed conditions to the node with an "upsert" strategy.
// If the local state is not dirty, this is a no-op.
// If a managed condition does not exist, or has been removed by another API client, it will be appended to the node's conditions.
// If a managed condition already exists, it will be replaced by our local copy.
func (e *nodeExporter) reportManagedConditions(ctx context.Context) error {
	e.managedConditionsLock.Lock()
	defer e.managedConditionsLock.Unlock()
	if !e.managedConditionsDirty {
		return nil
	}
	log.FromContext(ctx).Info("reporting managed conditions")
	var oldNode corev1.Node
	if err := e.kubeClient.Get(ctx, e.nodeKey, &oldNode); err != nil {
		return err
	}
	newNode := oldNode.DeepCopy()
	conditions := newNode.Status.Conditions
	for _, managedCondition := range e.managedConditions {
		found := false
		for i, condition := range conditions {
			if managedCondition.Type == condition.Type {
				newNode.Status.Conditions[i] = managedCondition
				found = true
				break
			}
		}
		if !found {
			newNode.Status.Conditions = append(newNode.Status.Conditions, managedCondition)
		}
	}
	if err := e.kubeClient.Status().Patch(ctx, newNode, client.MergeFrom(&oldNode)); err != nil {
		return err
	}
	e.managedConditionsDirty = false
	log.FromContext(ctx).Info("reported node conditions")
	return nil
}
