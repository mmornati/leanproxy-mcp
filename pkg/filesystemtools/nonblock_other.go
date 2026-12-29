//go:build !unix

package filesystemtools

// openNonblock is a no-op where O_NONBLOCK does not exist; the stat before
// every open is what keeps special files out there.
const openNonblock = 0
