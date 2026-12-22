package networking

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/monitors/networking/efa"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
)

// ~~~~ EFA rail retransmissions (EFARailHighRetransmission) ~~~~

// The rail retransmission check compares each EFA rail with the other rails on
// the node instead of using fixed thresholds. NCCL spreads traffic across the
// rails, so healthy rails retransmit at similar rates, and a rail whose path
// through the network is degraded stands out against the median of the others
// whatever the load. Rates are per packet sent, so rails carrying different
// amounts of traffic can be compared, and idle rails are left out.
const (
	// efaRetransMinRails is how many busy rails a node needs before rails are
	// compared: with fewer, a median can't tell which rail is the odd one out.
	efaRetransMinRails = 3
	// efaRetransMinTxPkts is how many packets a rail must have sent since the
	// last check to be compared, so idle rails' small counts are left out.
	efaRetransMinTxPkts = 100_000
	// efaRetransOutlierFactor is how many times the median of the other rails
	// a rail's rate must be to stand out.
	efaRetransOutlierFactor = 10
	// efaRetransMinRate is the smallest share of packets retransmitted that is
	// reported, so small differences between healthy rails are not.
	efaRetransMinRate = 0.001
	// efaRetransMinTimeouts is the smallest number of retransmit timeouts
	// since the last check that is reported.
	efaRetransMinTimeouts = 50
	// efaRetransOutlierThreshold is how many consecutive checks must find a
	// rail standing out before EFARailHighRetransmission is reported, so a
	// short burst is not.
	efaRetransOutlierThreshold = 3
)

// efaRailDelta is what a rail did between two checks.
type efaRailDelta struct {
	name                   string
	txPkts, retransPkts    uint64
	retransTimeoutEvents   uint64
	retransRate            float64 // retransmitted packets per packet sent
	timeoutsPerMillionPkts float64 // retransmit timeouts per million packets sent
}

func (m *NetworkingMonitor) handleEFARailRetransmissions(ctx context.Context, now time.Time) error {
	if slices.Contains(m.runtimeContext.Tags(), config.Hybrid) {
		// EFA is only available on EC2 instances.
		return nil
	}
	rails, skipped, err := efa.EFARailCounters()
	if err != nil {
		return fmt.Errorf("failed to read EFA rail counters: %w", err)
	}
	m.logSkippedEFARails(ctx, rails, skipped)
	return m.checkEFARailRetransmissions(ctx, rails, now)
}

// logSkippedEFARails logs, once per rail or device, that it was left out of
// the retransmission check because a file couldn't be read, so a check that
// can't read the node does not stay silent. A rail that can be read again is
// logged again if it fails later.
func (m *NetworkingMonitor) logSkippedEFARails(ctx context.Context, rails []efa.EFARail, skipped []efa.EFARailSkip) {
	for _, rail := range rails {
		delete(m.efaRailSkipLogged, rail.Name)
	}
	for _, skip := range skipped {
		if m.efaRailSkipLogged[skip.Name] {
			continue
		}
		log.FromContext(ctx).Error(skip.Err, "skipping EFA rail in the retransmission check", "rail", skip.Name)
		m.efaRailSkipLogged[skip.Name] = true
	}
}

// checkEFARailRetransmissions reports EFARailHighRetransmission when an EFA
// rail retransmits many times more than the other rails on the node, for
// efaRetransOutlierThreshold consecutive checks. A rail stands out when its
// share of packets retransmitted is at least efaRetransOutlierFactor times the
// median of the other rails and at least efaRetransMinRate, or its retransmit
// timeouts per packet sent are at least efaRetransOutlierFactor times the
// median of the other rails and number at least efaRetransMinTimeouts.
//
// Each counter is compared with its own value at the last check. A rail's
// first reading, or a reading after its counters went down, as when the
// driver reloads, is only recorded. All rails standing out are reported in
// one Warning. The cause is usually the network rather than the node, so it
// is never more than a Warning.
func (m *NetworkingMonitor) checkEFARailRetransmissions(ctx context.Context, rails []efa.EFARail, now time.Time) error {
	previous := m.efaRailSamples
	m.efaRailSamples = make(map[string]efa.EFARail, len(rails))
	var busy []efaRailDelta
	for _, rail := range rails {
		m.efaRailSamples[rail.Name] = rail
		last, seen := previous[rail.Name]
		if !seen || rail.TxPkts < last.TxPkts || rail.RetransPkts < last.RetransPkts || rail.RetransTimeoutEvents < last.RetransTimeoutEvents {
			continue
		}
		delta := efaRailDelta{
			name:                 rail.Name,
			txPkts:               rail.TxPkts - last.TxPkts,
			retransPkts:          rail.RetransPkts - last.RetransPkts,
			retransTimeoutEvents: rail.RetransTimeoutEvents - last.RetransTimeoutEvents,
		}
		if delta.txPkts < efaRetransMinTxPkts {
			continue
		}
		delta.retransRate = float64(delta.retransPkts) / float64(delta.txPkts)
		delta.timeoutsPerMillionPkts = float64(delta.retransTimeoutEvents) * 1e6 / float64(delta.txPkts)
		busy = append(busy, delta)
	}

	outlierChecks := make(map[string]int, len(busy))
	var details, outliers []string
	if len(busy) >= efaRetransMinRails {
		for i, rail := range busy {
			var otherRates, otherTimeouts []float64
			for j, other := range busy {
				if i != j {
					otherRates = append(otherRates, other.retransRate)
					otherTimeouts = append(otherTimeouts, other.timeoutsPerMillionPkts)
				}
			}
			medianRate, medianTimeouts := median(otherRates), median(otherTimeouts)
			var found []string
			if rail.retransRate >= efaRetransMinRate && rail.retransRate >= efaRetransOutlierFactor*medianRate {
				found = append(found, fmt.Sprintf("retransmitted %s of packets (median of other rails %s)", percent(rail.retransRate), percent(medianRate)))
			}
			if rail.retransTimeoutEvents >= efaRetransMinTimeouts && rail.timeoutsPerMillionPkts >= efaRetransOutlierFactor*medianTimeouts {
				found = append(found, fmt.Sprintf("had %d retransmit timeouts, %.3g per million packets (median of other rails %.3g)", rail.retransTimeoutEvents, rail.timeoutsPerMillionPkts, medianTimeouts))
			}
			if len(found) == 0 {
				continue
			}
			checks := m.efaRailOutlierChecks[rail.name] + 1
			outlierChecks[rail.name] = checks
			if checks >= efaRetransOutlierThreshold {
				outliers = append(outliers, rail.name)
				details = append(details, rail.name+" "+strings.Join(found, ", "))
			}
		}
	}
	// rails that stopped standing out, went idle or are gone start over.
	m.efaRailOutlierChecks = outlierChecks
	if len(details) == 0 {
		m.efaRailRetransNotified.Reset()
		return nil
	}
	slices.Sort(details)
	slices.Sort(outliers)
	return notifyEFADevices(ctx, m.manager, m.efaRailRetransNotified, strings.Join(outliers, ","), now,
		reasons.EFARailHighRetransmission.
			Builder().
			Message(fmt.Sprintf("EFA rail retransmitting far more than the other %d rails since the last check: %s", len(busy)-1, strings.Join(details, "; "))).
			Build(),
	)
}

// median returns the middle value of values, or the mean of the two middle
// values when there is an even number of them. values is reordered.
func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

// percent formats a share as a percentage, for example 0.021 as "2.1%".
func percent(share float64) string {
	return fmt.Sprintf("%.3g%%", share*100)
}
