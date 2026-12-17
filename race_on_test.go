//go:build race

package main

// raceEnabled says the tests run under the race detector, which slows code ten times or
// more: a test of how long something takes allows for it.
const raceEnabled = true
