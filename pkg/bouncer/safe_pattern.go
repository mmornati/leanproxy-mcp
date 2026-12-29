package bouncer

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
)

var (
	ErrDangerousPattern = errors.New("dangerous regex pattern detected")
)

// Limits on custom patterns.
//
// Go's regexp package is an RE2 implementation: it never backtracks
// exponentially, so the classic "ReDoS" shapes ((a+)+, (a|a)*, (.*)*) are
// harmless here and are accepted. What does cost is the size of the compiled
// program: matching is O(len(input) * len(program)), and the program of a
// pattern with large counted repetitions is much bigger than its source
// ("[a-z]{1000}" is 11 bytes and a thousand instructions). Those two sizes
// are therefore what is bounded.
const (
	// MaxPatternLength is the longest custom pattern accepted, in bytes.
	MaxPatternLength = 10000
	// MaxPatternProgramSize is the largest compiled program accepted, in
	// instructions. The largest built-in pattern compiles to a few hundred.
	MaxPatternProgramSize = 5000
)

var validationCache struct {
	sync.RWMutex
	patterns map[string]error
}

func init() {
	validationCache.patterns = make(map[string]error)
}

// ValidatePattern reports whether a custom pattern is cheap enough to run
// over every payload: see MaxPatternLength and MaxPatternProgramSize. The
// error wraps ErrDangerousPattern.
func ValidatePattern(pattern string) error {
	if pattern == "" {
		return nil
	}

	validationCache.RLock()
	cached, ok := validationCache.patterns[pattern]
	validationCache.RUnlock()
	if ok {
		return cached
	}

	err := checkPatternCost(pattern)

	validationCache.Lock()
	validationCache.patterns[pattern] = err
	validationCache.Unlock()

	return err
}

// checkPatternCost applies the size limits. A pattern that does not parse is
// not reported here: compiling it gives the precise syntax error.
func checkPatternCost(pattern string) error {
	if len(pattern) > MaxPatternLength {
		return fmt.Errorf("%w: pattern is %d bytes long, the limit is %d", ErrDangerousPattern, len(pattern), MaxPatternLength)
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return nil
	}
	if n := len(prog.Inst); n > MaxPatternProgramSize {
		return fmt.Errorf("%w: pattern compiles to %d instructions, the limit is %d (reduce counted repetitions such as {1000})", ErrDangerousPattern, n, MaxPatternProgramSize)
	}
	return nil
}

func SafeCompile(pattern string) (*regexp.Regexp, error) {
	if err := ValidatePattern(pattern); err != nil {
		return nil, err
	}
	return regexp.Compile(pattern)
}

func SafeCompileMust(pattern string) *regexp.Regexp {
	re, err := SafeCompile(pattern)
	if err != nil {
		panic("safe compile failed: " + err.Error())
	}
	return re
}

func IsPatternSafe(pattern string) bool {
	return ValidatePattern(pattern) == nil
}

func FindDangerousPatterns(patterns []string) (unsafe []string, err error) {
	for _, p := range patterns {
		if err := ValidatePattern(p); err != nil {
			unsafe = append(unsafe, fmt.Sprintf("%s: %v", p, err))
		}
	}
	return unsafe, nil
}

func StripComments(pattern string) string {
	result := strings.Builder{}
	inCharClass := false
	i := 0
	for i < len(pattern) {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			result.WriteByte(pattern[i])
			result.WriteByte(pattern[i+1])
			i += 2
			continue
		}
		if pattern[i] == '[' && !inCharClass {
			inCharClass = true
			result.WriteByte(pattern[i])
			i++
			continue
		}
		if pattern[i] == ']' && inCharClass {
			inCharClass = false
			result.WriteByte(pattern[i])
			i++
			continue
		}
		if pattern[i] == '#' && !inCharClass {
			for i < len(pattern) && pattern[i] != '\n' {
				i++
			}
			continue
		}
		result.WriteByte(pattern[i])
		i++
	}
	return result.String()
}
