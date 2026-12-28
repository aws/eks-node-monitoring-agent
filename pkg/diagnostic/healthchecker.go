package diagnostic

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// healthcheckerURL is the eks-healthchecker metrics endpoint on EKS Auto
// nodes. A variable so that tests can point it at a fake.
var healthcheckerURL = "http://127.0.0.1:62346/metrics"

var healthcheckerClient = &http.Client{Timeout: 3 * time.Second}

// healthcheckerColumns are the counters written per service, in order. The
// first three are eks_healthcheck_checks_total by result; "internal" is
// eks_healthcheck_errors_total, the checker's own failures.
var healthcheckerColumns = []string{"healthy", "unhealthy", "error", "internal"}

var (
	promLineRe  = regexp.MustCompile(`^(eks_healthcheck_\w+)\{([^}]*)\}\s+(\S+)`)
	promLabelRe = regexp.MustCompile(`(\w+)="([^"]*)"`)
)

// parseHealthchecker returns service -> column -> count.
func parseHealthchecker(data []byte) map[string]map[string]uint64 {
	services := make(map[string]map[string]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		m := promLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		labels := make(map[string]string)
		for _, l := range promLabelRe.FindAllStringSubmatch(m[2], -1) {
			labels[l[1]] = l[2]
		}
		value, err := strconv.ParseFloat(m[3], 64)
		if err != nil || labels["service"] == "" {
			continue
		}
		var column string
		switch m[1] {
		case "eks_healthcheck_checks_total":
			column = labels["result"]
		case "eks_healthcheck_errors_total":
			column = "internal"
		default:
			continue
		}
		if services[labels["service"]] == nil {
			services[labels["service"]] = make(map[string]uint64)
		}
		services[labels["service"]][column] = uint64(value)
	}
	return services
}

// healthcheckerDelta writes eks-healthchecker's probe counts per service with
// their change since the previous cycle. The health checker is what feeds the
// systemd watchdog of these units, so this is the reason behind a restart
// count in the systemd section: a unit killed by its watchdog has unhealthy
// or error probes in the same interval. The totals since boot always include
// errors from probing units before they started, so the change is what tells
// a current problem apart.
type healthcheckerDelta struct {
	now func() time.Time

	mu     sync.Mutex
	prev   map[string]map[string]uint64
	prevAt time.Time
}

var sharedHealthchecker = &healthcheckerDelta{now: time.Now}

func (h *healthcheckerDelta) collect(ctx context.Context) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthcheckerURL, nil)
	if err != nil {
		return []byte(fmt.Sprintf("failed to build request due to: %s", err))
	}
	resp, err := healthcheckerClient.Do(req)
	if err != nil {
		return []byte(fmt.Sprintf("eks-healthchecker metrics not available: %s", err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return []byte(fmt.Sprintf("failed to read eks-healthchecker metrics due to: %s", err))
	}
	if resp.StatusCode != http.StatusOK {
		return []byte(fmt.Sprintf("eks-healthchecker metrics: %s", resp.Status))
	}
	cur := parseHealthchecker(data)
	now := h.now()
	if len(cur) == 0 {
		return []byte("no eks_healthcheck metrics")
	}

	type row struct {
		service string
		bad     uint64 // unhealthy, error and internal in the interval (or total)
		cells   []string
	}
	var rows []row
	for service, counts := range cur {
		r := row{service: service}
		for _, column := range healthcheckerColumns {
			total := counts[column]
			cell := strconv.FormatUint(total, 10)
			change := total
			if before, seen := h.prev[service][column]; seen && total >= before {
				change = total - before
				cell += fmt.Sprintf("(+%d)", change)
			}
			if column != "healthy" {
				r.bad += change
			}
			r.cells = append(r.cells, cell)
		}
		rows = append(rows, r)
	}
	// services with failing probes first, because this section is cut from
	// the end.
	sort.Slice(rows, func(i, j int) bool {
		if (rows[i].bad > 0) != (rows[j].bad > 0) {
			return rows[i].bad > 0
		}
		return rows[i].service < rows[j].service
	})

	var out bytes.Buffer
	if h.prev != nil {
		fmt.Fprintf(&out, "probe counts (+change over the last %s)\n", now.Sub(h.prevAt).Round(time.Second))
	}
	w := tabwriter.NewWriter(&out, 0, 0, 1, ' ', 0)
	fmt.Fprintln(w, "SERVICE\t"+strings.ToUpper(strings.Join(healthcheckerColumns, "\t")))
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\n", r.service, strings.Join(r.cells, "\t"))
	}
	_ = w.Flush()

	h.prev, h.prevAt = cur, now
	return out.Bytes()
}
