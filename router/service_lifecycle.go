package router

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/robfig/cron/v3"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/pkg/egress"
)

var draining atomic.Bool
var remoteSlots = make(chan struct{}, 12)
var feedWake = make(chan struct{}, 1)

// Keep the OIDC provider's /ready and /healthz independent. Container probes
// use loopback, so handle them before canonical redirects or cookie lookup.
func serviceHealth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		live := r.URL.Path == "/-/live"
		ready := r.URL.Path == "/-/ready"
		if !live && !ready && !draining.Load() {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if (live || ready) && r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(405)
			return
		}
		if !live && (draining.Load() || !ready || !databaseAvailable(r.Context())) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		if r.Method != "HEAD" {
			_, _ = w.Write([]byte("ok\n"))
		}
	})
}
func databaseAvailable(ctx context.Context) bool {
	if solitudes.System == nil || solitudes.System.DB == nil {
		return false
	}
	db, err := solitudes.System.DB.DB()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return err == nil && db.PingContext(ctx) == nil
}

type scheduledJob struct {
	name              string
	initial, interval time.Duration
	wake              <-chan struct{}
	work              func()
}

func recoverWorker(name string) {
	if value := recover(); value != nil {
		// A panic may contain a feed URL or an authorization response.
		log.Printf("background task %s interrupted (%T)", name, value)
	}
}

// Limit work across queues without changing per-host order or consuming an
// attempt for an item still waiting when SIGTERM arrives.
func runRemoteJob(work func()) bool {
	remoteSlots <- struct{}{}
	defer func() { <-remoteSlots }()
	if draining.Load() {
		return false
	}
	work()
	return true
}

func (j scheduledJob) loop(ctx context.Context) {
	timer := time.NewTimer(j.initial)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-j.wake:
		}
		if ctx.Err() != nil || draining.Load() {
			return
		}
		timer.Reset(j.interval)
		func() { defer recoverWorker(j.name); j.work() }()
	}
}

func scheduledJobs(now time.Time) []scheduledJob {
	remote := func(name string, wake <-chan struct{}, run func()) scheduledJob {
		return scheduledJob{name: name, interval: time.Minute, wake: wake, work: func() {
			if egress.Configured() {
				run()
			}
		}}
	}
	maintenance, _ := cron.ParseStandard("17 * * * *")
	return []scheduledJob{
		remote("verify Webmention", webmentionWake, func() { verifyDueWebmentions(publicFetchClient()) }),
		remote("send Webmention", outgoingWebmentionWake, func() { sendDueWebmentions(newFediverseClient()) }),
		remote("deliver activities", deliveryWake, deliverDueActivities),
		{name: "deliver notifications", interval: 10 * time.Second, work: func() {
			if egress.Configured() {
				deliverNotifications()
			}
		}},
		{name: "notification maintenance", interval: time.Hour, work: cleanNotifications},
		remote("discover mentions", nil, func() {
			if activityPubEnabled() {
				discoverDueMentions(time.Now())
			}
		}),
		remote("poll feeds", feedWake, func() { pollDueFeeds(time.Now()) }),
		remote("fetch discussions", threadFetchWake, fetchPendingThreads),
		{name: "image cache", interval: time.Hour, work: pruneImageCache},
		remoteMaintenanceJob(),
		{name: "database maintenance", initial: maintenance.Next(now).Sub(now), interval: time.Hour, work: solitudes.MaintainDatabase},
		{name: "operation history", interval: time.Minute, work: func() { saveOperationHistory(context.Background()) }},
	}
}

// Session locks require a dedicated connection. Using the application pool
// for this would starve sites configured with a one-connection pool.
func workerLease(ctx context.Context, dsn string) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	var owner bool
	err = c.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtext('solitudes.workers'),hashtext(current_schema()))").Scan(&owner)
	if err != nil || !owner {
		_ = c.Close(ctx)
		if err == nil {
			err = errors.New("background workers already active")
		}
		return nil, err
	}
	return c, nil
}

func serveUntilStopped(ctx context.Context, ln net.Listener, app http.Handler, jobs []scheduledJob, grace time.Duration) error {
	workers, stop := context.WithCancel(ctx)
	defer stop()
	server := &http.Server{Handler: app, ReadHeaderTimeout: 10 * time.Second}
	var group sync.WaitGroup
	for _, job := range jobs {
		group.Go(func() { job.loop(workers) })
	}
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(ln); stop() }()
	<-workers.Done()
	draining.Store(true)
	deadline, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	done := make(chan struct{})
	go func() { group.Wait(); close(done) }()
	if err := server.Shutdown(deadline); err != nil {
		_ = server.Close()
		return err
	}
	if err := <-finished; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	select {
	case <-done:
		return nil
	case <-deadline.Done():
		return deadline.Err()
	}
}

// Serve runs one owner per schema and releases its lock after HTTP and queues drain.
func Serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	lease, err := workerLease(ctx, solitudes.System.Config().Database)
	if err != nil {
		return fmt.Errorf("worker ownership unavailable (%T)", err)
	}
	defer lease.Close(context.Background())
	syncFederationStates()
	app := newApp()
	if globalDynamicEngine.engine == nil {
		return errors.New("templates unavailable")
	}
	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	jobs := scheduledJobs(time.Now())
	var lost atomic.Bool
	jobs = append(jobs, scheduledJob{name: "worker ownership", interval: 5 * time.Second, work: func() {
		// Cancelling a pgx query can close its connection. Keep the lease
		// until in-flight writes finish even when SIGTERM arrives mid-ping.
		check, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if lease.Ping(check) != nil && ctx.Err() == nil {
			lost.Store(true)
			stop()
		}
	}})
	err = serveUntilStopped(ctx, ln, app, jobs, 25*time.Second)
	if err == nil {
		saveOperationHistory(context.Background())
		if solitudes.System.Search != nil {
			err = solitudes.System.Search.Close()
		}
	}
	if lost.Load() {
		return errors.New("worker ownership lost")
	}
	return err
}
