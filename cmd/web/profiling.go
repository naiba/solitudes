//go:build profiling

package main

// Built with -tags profiling, the server also serves net/http/pprof on
// 127.0.0.1:6060 for CPU, heap and allocation profiles. Release builds do
// not include it.

import (
	"log"
	"net/http"
	_ "net/http/pprof"
	"runtime"
)

func init() {
	// Sample contention too, for the mutex and block profiles.
	runtime.SetMutexProfileFraction(5)
	runtime.SetBlockProfileRate(100000)
	go func() {
		log.Println("profiling on http://127.0.0.1:6060/debug/pprof/")
		log.Println(http.ListenAndServe("127.0.0.1:6060", nil))
	}()
}
