//go:build race

package bouncer

// raceEnabled: the race detector makes the regexp engine several times
// slower; timing tests use smaller inputs under it.
const raceEnabled = true
