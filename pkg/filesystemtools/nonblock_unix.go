//go:build unix

package filesystemtools

import "syscall"

// openNonblock is OR-ed into the flags of every open. On a regular file it
// changes nothing; on a FIFO (or any other special file that slipped in
// between the stat and the open) it makes open(2) return immediately instead
// of blocking until a peer shows up.
const openNonblock = syscall.O_NONBLOCK
