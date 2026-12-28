//go:build race

package fastmatch

// The race detector slows the standard engine more than twentyfold, and the
// equivalence tests are single-threaded: under it they run a sample, and the
// full counts run without it.
const scale = 12
