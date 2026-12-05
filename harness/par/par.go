// Package par runs independent test cases on every core. Results come back
// in case order, so aggregates, logs and the first reported failure are the
// same as a sequential run whatever the scheduling.
package par

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// Workers is n if positive, else GOMAXPROCS.
func Workers(n int) int {
	if n > 0 {
		return n
	}
	return runtime.GOMAXPROCS(0)
}

// Map calls f(worker, i) for every i in [0, n) on up to workers goroutines
// (workers <= 0: GOMAXPROCS) and returns the results indexed by i. worker
// (0..workers-1) identifies the calling goroutine, for per-worker state such
// as a solver process. Cases are handed out in increasing order.
func Map[T any](n, workers int, f func(worker, i int) T) []T {
	workers = min(Workers(workers), max(n, 1))
	out := make([]T, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				out[i] = f(w, i)
			}
		}(w)
	}
	wg.Wait()
	return out
}
