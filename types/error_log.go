package types

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Problem is a failure the run tolerated instead of exiting non-zero, e.g. a resource that could not be cleaned up.
type Problem struct {
	Time    time.Time
	Source  string    // component that hit the problem: "TERMINATION", "CLEANUP", "STOP", "NOTIFICATION", "BUDGET_NOTIFICATION", "OPERATION", "MAIN"
	Cloud   CloudType // empty when the problem is not tied to a single cloud
	Message string
}

// ErrorLog collects the problems of a run in one place and writes each one to its writer as soon as it is added,
// so the problems found so far are kept even if the run is killed later. Safe for concurrent use.
type ErrorLog struct {
	mu       sync.Mutex
	out      io.Writer
	problems []Problem
	writeErr error            // first write error, reported by Err
	now      func() time.Time // injectable for deterministic tests
}

// NewErrorLog returns an ErrorLog that writes one line per problem to out.
func NewErrorLog(out io.Writer) *ErrorLog {
	return &ErrorLog{out: out, now: time.Now}
}

// Add records err as a problem of source, tied to cloud (empty when it is not tied to a single cloud). The problem is
// stamped with the current UTC time and written to the writer right away. A nil err is ignored. Add does not log.
func (l *ErrorLog) Add(source string, cloud CloudType, err error) {
	if err == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	problem := Problem{
		Time:    l.now().UTC(),
		Source:  source,
		Cloud:   cloud,
		Message: err.Error(),
	}
	l.problems = append(l.problems, problem)
	if _, writeErr := fmt.Fprintln(l.out, FormatProblem(problem)); writeErr != nil && l.writeErr == nil {
		l.writeErr = writeErr
	}
}

// Problems returns a copy of the recorded problems, in the order they were added.
func (l *ErrorLog) Problems() []Problem {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Problem(nil), l.problems...)
}

// Err returns the first error hit while writing to the writer, nil if none.
func (l *ErrorLog) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.writeErr
}

// FormatProblem returns the single line that represents p in the error log and in the console summary:
// "<RFC3339 time> [SOURCE] [CLOUD] message". The cloud part is omitted when it is empty, and newlines inside the
// message are replaced with "; " so each problem stays on one line.
func FormatProblem(p Problem) string {
	var line strings.Builder
	line.WriteString(p.Time.UTC().Format(time.RFC3339))
	line.WriteString(" [" + p.Source + "]")
	if p.Cloud != "" {
		line.WriteString(" [" + p.Cloud.String() + "]")
	}
	line.WriteString(" " + flattenNewlines(p.Message))
	return line.String()
}

func flattenNewlines(message string) string {
	message = strings.ReplaceAll(message, "\r\n", "\n")
	return strings.ReplaceAll(message, "\n", "; ")
}
