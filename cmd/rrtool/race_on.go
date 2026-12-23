//go:build race

package main

import "runtime"

// raceEnabled says the binary was built with -race.
const raceEnabled = true

// raceErrors is how many data races the detector has reported so far.
func raceErrors() int { return runtime.RaceErrors() }
