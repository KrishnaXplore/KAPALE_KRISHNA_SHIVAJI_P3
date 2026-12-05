//go:build race

package checkout_test

// raceEnabled: latency gates are meaningless under the race detector.
const raceEnabled = true
