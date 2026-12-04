//go:build race

package rule

// raceOn: the race detector slows matching about tenfold, so timing checks are off.
const raceOn = true
