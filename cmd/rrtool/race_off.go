//go:build !race

package main

// raceEnabled says the binary was built with -race.
const raceEnabled = false

func raceErrors() int { return 0 }
