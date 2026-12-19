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
