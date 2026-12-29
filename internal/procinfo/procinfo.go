// Package procinfo identifies processes across restarts of the proxy. A pid
// alone does not: the kernel reuses pids, so a pid recorded in a file by a
// previous run may name an unrelated process by the time the file is read.
// A pid together with the start time the kernel recorded for it does.
package procinfo

// StartToken returns an opaque value identifying the process that holds
// pid right now: the start time the kernel recorded for it. Two calls
// return the same token exactly when they saw the same process, so a token
// stored next to a pid tells later whether that pid still names the
// process it named then.
//
// ok is false when there is no such process, or when this platform cannot
// tell (callers then fall back to whatever they did with the pid alone).
func StartToken(pid int) (token string, ok bool) {
	if pid <= 0 {
		return "", false
	}
	return startToken(pid)
}

// Same reports whether pid still names the process that had token as its
// StartToken. An empty token (written by a version or platform that had
// none) or a platform that cannot tell answers unknown=true: the caller
// decides what a pid alone is worth to it.
func Same(pid int, token string) (same, unknown bool) {
	if token == "" {
		return false, true
	}
	now, ok := StartToken(pid)
	if !ok {
		if !Supported() {
			return false, true
		}
		return false, false // no such process any more
	}
	return now == token, false
}
