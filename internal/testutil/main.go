// Package testutil holds what the test-infrastructure packages (pgtest,
// redistest) share. Its subpackages give tests real dependencies.
package testutil

import (
	"flag"
	"fmt"
	"os"
	"testing"
)

// StartFunc starts one test dependency and returns the function that stops it.
// Under -short it should start nothing and return a no-op.
type StartFunc func() (stop func(), err error)

// Main parses flags, starts every dependency in order, runs the tests, stops
// the dependencies in reverse order and exits with the tests' code. Call it
// from TestMain:
//
//	func TestMain(m *testing.M) { testutil.Main(m, pgtest.Start, redistest.Start) }
func Main(m *testing.M, starts ...StartFunc) {
	os.Exit(run(m, starts))
}

func run(m *testing.M, starts []StartFunc) int {
	flag.Parse() // testing.Short() is only meaningful after this
	var stops []func()
	defer func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}()
	for _, start := range starts {
		stop, err := start()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		stops = append(stops, stop)
	}
	return m.Run()
}
