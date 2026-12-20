package tunnel

import (
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/ingress/origins"
	v3 "github.com/cloudflare/cloudflared/quic/v3"
)

const (
	virtualOriginDNSFamily = "cloudflared_virtual_origins_dns_requests_total"
	udpTotalFlowsFamily    = "cloudflared_udp_total_flows"
	icmpDroppedFamily      = "cloudflared_icmp_dropped_packets"
)

// familyTotal sums every counter and gauge sample of one metric family as the
// registry exposes it, and reports whether the family was present at all.
func familyTotal(t *testing.T, gatherer prometheus.Gatherer, name string) (float64, bool) {
	t.Helper()

	families, err := gatherer.Gather()
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != name {
			continue
		}

		var total float64
		for _, metric := range family.GetMetric() {
			total += metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
		}

		return total, true
	}

	return 0, false
}

// bootstrapAttempt registers the collector sets one StartTunnel attempt
// constructs, through the same vendored constructors: origins.NewMetrics
// always, v3.NewMetrics only when the attempt got past edge resolution.
type bootstrapAttempt struct {
	pastEdgeResolution bool
}

// TestRetrySafeRegisterer_ExposesLatestAttemptCollectors pins that a scrape
// after a retried start reads the collectors of the attempt that is running,
// not those of an earlier failed attempt that registered first.
func TestRetrySafeRegisterer_ExposesLatestAttemptCollectors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		attempts []bootstrapAttempt
	}{
		{name: "failed after edge resolution, then retried", attempts: []bootstrapAttempt{{true}, {true}}},
		{name: "failed on edge resolution, then retried", attempts: []bootstrapAttempt{{false}, {true}}},
		{name: "failed on edge resolution, failed after it, then retried", attempts: []bootstrapAttempt{{false}, {true}, {true}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := prometheus.NewRegistry()
			wrapped := retrySafeRegisterer{reg}

			var (
				originMetrics   origins.Metrics
				datagramMetrics v3.Metrics
			)

			for _, attempt := range tt.attempts {
				// The previous attempt's goroutines may still write to the
				// collectors it built; those writes must not reach a scrape.
				if originMetrics != nil {
					originMetrics.IncrementDNSUDPRequests()
				}

				if datagramMetrics != nil {
					datagramMetrics.IncrementFlows(0)
					datagramMetrics.DroppedICMPPackets(0, v3.DroppedWriteFailed)
				}

				originMetrics = origins.NewMetrics(wrapped)
				if attempt.pastEdgeResolution {
					datagramMetrics = v3.NewMetrics(wrapped)
				}
			}

			// More than any stale write above, so a stale collector cannot
			// match by coincidence.
			const liveWrites = 3
			for range liveWrites {
				originMetrics.IncrementDNSUDPRequests()
				datagramMetrics.IncrementFlows(0)
				datagramMetrics.DroppedICMPPackets(0, v3.DroppedWriteFailed)
			}

			for _, name := range []string{virtualOriginDNSFamily, udpTotalFlowsFamily, icmpDroppedFamily} {
				got, present := familyTotal(t, reg, name)
				require.True(t, present, name)
				assert.InDelta(t, liveWrites, got, 0, name)
			}
		})
	}
}

// TestRetrySafeRegisterer_SameCollectorTwiceIsNoOp pins that a collector
// registered once per process -- or the same instance arriving again -- keeps
// its value: only a different instance describing the same metric replaces
// what the registry exposes.
func TestRetrySafeRegisterer_SameCollectorTwiceIsNoOp(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	wrapped := retrySafeRegisterer{reg}

	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "retry_safe_same_instance_total", Help: "h"})
	wrapped.MustRegister(counter)
	counter.Add(3)
	wrapped.MustRegister(counter)

	got, present := familyTotal(t, reg, "retry_safe_same_instance_total")
	require.True(t, present)
	assert.InDelta(t, 3, got, 0)
}

// TestRetrySafeRegisterer_PlainRegistrationUntouched pins that a collector
// registered on the underlying registry directly -- what an init() does
// before the wrapper is installed -- is not replaced by a later duplicate.
func TestRetrySafeRegisterer_PlainRegistrationUntouched(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "retry_safe_plain_total", Help: "h"})
	reg.MustRegister(counter)
	counter.Add(5)

	retrySafeRegisterer{reg}.MustRegister(
		prometheus.NewCounter(prometheus.CounterOpts{Name: "retry_safe_plain_total", Help: "h"}))

	got, present := familyTotal(t, reg, "retry_safe_plain_total")
	require.True(t, present)
	assert.InDelta(t, 5, got, 0)
}

// TestRetrySafeRegisterer_ReplaceUnderScrape pins that replacing a collector
// while scrapes run concurrently is race-free and that no scrape misses the
// family. Run with -race. A plain Counter, not a vec: a vec with no series
// yet is absent from every scrape regardless of registration.
func TestRetrySafeRegisterer_ReplaceUnderScrape(t *testing.T) {
	t.Parallel()

	const name = "retry_safe_replace_under_scrape_total"

	newCounter := func() prometheus.Counter {
		return prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: "h"})
	}

	reg := prometheus.NewRegistry()
	wrapped := retrySafeRegisterer{reg}
	wrapped.MustRegister(newCounter())

	done := make(chan struct{})

	var (
		scrapes         sync.WaitGroup
		scraped, missed int
	)

	scrapes.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}

			scraped++

			if _, present := familyTotal(t, reg, name); !present {
				missed++
			}
		}
	})

	var previous prometheus.Counter
	for range 2000 {
		if previous != nil {
			previous.Inc()
		}

		previous = newCounter()
		wrapped.MustRegister(previous)
	}

	close(done)
	scrapes.Wait()

	require.Positive(t, scraped)
	assert.Zero(t, missed, "scrapes that did not see the family")
}
