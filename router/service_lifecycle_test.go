package router

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type drainListener struct {
	net.Listener
	closed chan struct{}
}

func (l drainListener) Close() error {
	err := l.Listener.Close()
	close(l.closed)
	return err
}

func TestServiceAllowsOnlyInflightWorkDuringDrain(t *testing.T) {
	defer draining.Store(false)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := drainListener{listener, make(chan struct{})}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	started, allow := make(chan struct{}), make(chan struct{})
	wake := make(chan struct{}, 1)
	var calls atomic.Int32
	job := scheduledJob{interval: time.Hour, wake: wake, work: func() {
		if calls.Add(1) == 1 {
			close(started)
			<-allow
		}
	}}
	app := serviceHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-started
		stop()
		<-ln.closed
		io.WriteString(w, "completed")
	}))
	done := make(chan error, 1)
	go func() { done <- serveUntilStopped(ctx, ln, app, []scheduledJob{job}, 3*time.Second) }()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		close(allow)
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "completed" {
		t.Error("request interrupted", string(body), err)
	}
	for path, code := range map[string]int{"/-/live": 200, "/-/ready": 503, "/": 503} {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != code {
			t.Error(path, w.Code)
		}
	}
	wake <- struct{}{}
	select {
	case <-done:
		t.Fatal("exited with a job in progress")
	default:
	}
	close(allow)
	if err := <-done; err != nil || calls.Load() != 1 {
		t.Error(err, calls.Load())
	}
}

func TestServiceDrainDeadline(t *testing.T) {
	defer draining.Store(false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	allow, exited := make(chan struct{}), make(chan struct{})
	job := scheduledJob{interval: time.Hour, work: func() { stop(); <-allow; close(exited) }}
	err = serveUntilStopped(ctx, ln, http.NotFoundHandler(), []scheduledJob{job}, 30*time.Millisecond)
	close(allow)
	<-exited
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestBackgroundPanicAndStop(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	wake := make(chan struct{}, 1)
	calls := 0
	job := scheduledJob{interval: time.Hour, wake: wake, work: func() {
		calls++
		if calls == 1 {
			wake <- struct{}{}
			panic("recovered")
		}
		stop()
	}}
	job.loop(ctx)
	if calls != 2 {
		t.Fatal(calls)
	}
	var completed atomic.Int32
	runGroupsAtOnce([]string{"first", "second"}, map[string][]int{"first": {1}, "second": {2}}, 1, newQueuePass(), func(i int) {
		if i == 1 {
			panic("interrupted")
		}
		completed.Add(1)
	})
	if completed.Load() != 1 || len(remoteSlots) != 0 {
		t.Error("lost next group or leaked capacity")
	}
}
