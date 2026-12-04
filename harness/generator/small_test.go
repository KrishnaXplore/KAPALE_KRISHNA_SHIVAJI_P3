package generator

import (
	"testing"

	"p3/internal/rules"
)

// Every small case compiles: the generator only emits valid rule versions.
func TestSmallCasesCompile(t *testing.T) {
	for seed := uint64(0); seed < 2000; seed++ {
		c := Small(seed, OracleLimits)
		if _, err := rules.Compile(c.Rules); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, c.Rules)
		}
	}
}
