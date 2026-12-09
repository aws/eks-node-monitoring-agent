package reasons

import "time"

// AllowanceExceeded lists the reasons the networking monitor reports when an
// ENA allowance-exceeded counter (ethtool -S) spikes.
var AllowanceExceeded = []ReasonMeta{
	BandwidthInExceeded,
	BandwidthOutExceeded,
	ConntrackExceeded,
	LinkLocalExceeded,
	PPSExceeded,
}

const (
	// AllowanceExceededCheckInterval is how often the networking monitor
	// reads the allowance-exceeded counters.
	AllowanceExceededCheckInterval = 5 * time.Minute

	// AllowanceExceededReNotifyInterval is how often AllowanceExceeded
	// Warnings may be reported for an interface. Once one is sent, none of
	// them is sent again for that interface until this passes. Every agent
	// Warning on a node shares one client-go spam-filter bucket, so reporting
	// every check would crowd out other Warning events.
	AllowanceExceededReNotifyInterval = 30 * time.Minute
)
