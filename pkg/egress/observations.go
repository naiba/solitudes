package egress

import (
	"sync/atomic"
	"time"
)

// Only timing is kept. A proxy tunnel failure can also be a refusal by
// the destination. It does not prove the proxy itself is down.
type requestObservations struct{ success, failure atomic.Int64 }

func (o *requestObservations) record(err error) {
	now := time.Now().Unix()
	if err != nil {
		o.failure.Store(now)
	} else {
		o.success.Store(now)
	}
}

// LastObservations returns Unix seconds for the current proxy, zero for
// events not yet seen. Reading this snapshot never opens a connection.
func LastObservations() (configured bool, tunnelOK, tunnelFail, dnsOK, dnsFail int64) {
	s := current.Load()
	if s == nil {
		return
	}
	return true, s.tunnels.success.Load(), s.tunnels.failure.Load(), s.dns.success.Load(), s.dns.failure.Load()
}

// Durations cover the current proxy only. No address, SQL or identity is kept.
type stageCounters struct{ count, failed, nanos atomic.Int64 }
type Stage struct{ Count, Failed, MeanMS int64 }

func (s *stageCounters) record(d time.Duration, failed bool) {
	s.nanos.Add(d.Nanoseconds())
	if failed {
		s.failed.Add(1)
	}
	s.count.Add(1)
}
func (s *stageCounters) snapshot() Stage {
	n := s.count.Load()
	return Stage{n, s.failed.Load(), s.nanos.Load() / max(1, n) / int64(time.Millisecond)}
}

type requestMetrics struct {
	dns, tunnel, tls, response, parsing stageCounters
	retried, recovered                  atomic.Int64
}
type Diagnostics struct {
	DNS, Tunnel, TLS, Response, Parsing Stage
	Retried, Recovered                  int64
}

func Snapshot() Diagnostics {
	s := current.Load()
	if s == nil {
		return Diagnostics{}
	}
	m := &s.metrics
	return Diagnostics{m.dns.snapshot(), m.tunnel.snapshot(), m.tls.snapshot(), m.response.snapshot(), m.parsing.snapshot(), m.retried.Load(), m.recovered.Load()}
}

// RecordParsing measures decoding separately from receiving HTTP headers.
func RecordParsing(start time.Time, err error) {
	if s := current.Load(); s != nil {
		s.metrics.parsing.record(time.Since(start), err != nil)
	}
}
