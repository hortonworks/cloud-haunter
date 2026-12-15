package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubFilter struct{}

func (stubFilter) Execute(items []types.CloudItem) ([]types.CloudItem, error) {
	return items, nil
}

func TestSelectFilters(t *testing.T) {
	filters := map[types.FilterType]types.Filter{
		types.LongRunningFilter: stubFilter{},
		types.IgnoredFilter:     stubFilter{},
	}
	cases := []struct {
		name          string
		list          string
		expectedNames []types.FilterType
		expectedErr   string
	}{
		{name: "no filter requested", list: ""},
		{name: "known filter", list: "longrunning", expectedNames: []types.FilterType{types.LongRunningFilter}},
		{name: "names are trimmed, case-insensitive and kept in order", list: " LongRunning ,IGNORED", expectedNames: []types.FilterType{types.LongRunningFilter, types.IgnoredFilter}},
		{name: "order follows the list", list: "ignored,longrunning", expectedNames: []types.FilterType{types.IgnoredFilter, types.LongRunningFilter}},
		{name: "unknown filter", list: "longruning", expectedErr: "filter is not found: longruning"},
		{name: "duplicates are applied once", list: "longrunning,LONGRUNNING", expectedNames: []types.FilterType{types.LongRunningFilter}},
		{name: "every unknown filter is reported", list: "ignored,longruning,igonred", expectedErr: "filter is not found: longruning, igonred"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matchedFilters, filterNames, err := selectFilters(filters, tc.list)

			if tc.expectedErr != "" {
				assert.EqualError(t, err, tc.expectedErr)
				assert.Empty(t, matchedFilters)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedNames, filterNames)
			assert.Len(t, matchedFilters, len(tc.expectedNames))
		})
	}
}

// useLogFile sends the log to the file at path for the duration of the test.
func useLogFile(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFormatter(&log.TextFormatter{})
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	assert.NoError(t, logToFile(path))
}

func TestLogToFileTruncatesAndWritesTheLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.log")
	assert.NoError(t, os.WriteFile(path, []byte("log of the previous run\n"), 0o644))

	useLogFile(t, path)
	log.Error("cleanup failed")

	content, err := os.ReadFile(path)
	assert.NoError(t, err)
	assert.NotContains(t, string(content), "previous run")
	assert.Contains(t, string(content), `level=error msg="cleanup failed"`)
}

func TestLogToFileFailsWhenTheFileCannotBeCreated(t *testing.T) {
	err := logToFile(filepath.Join(t.TempDir(), "missing", "run.log"))

	assert.Error(t, err)
}

// TestLogToFileWritesCrashes runs the test binary again, in a process that panics in a goroutine after logging,
// and verifies that the log file holds both the log and the panic.
func TestLogToFileWritesCrashes(t *testing.T) {
	if os.Getenv("CRASH_LOG_FILE") != "" {
		if err := logToFile(os.Getenv("CRASH_LOG_FILE")); err != nil {
			os.Exit(3)
		}
		log.Info("before the crash")
		done := make(chan struct{})
		go func() {
			defer close(done)
			panic("boom in a goroutine")
		}()
		<-done
		return
	}

	path := filepath.Join(t.TempDir(), "run.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLogToFileWritesCrashes$")
	cmd.Env = append(os.Environ(), "CRASH_LOG_FILE="+path)
	err := cmd.Run()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 2, exitErr.ExitCode())
	content, readErr := os.ReadFile(path)
	assert.NoError(t, readErr)
	assert.Contains(t, string(content), `msg="before the crash"`)
	assert.Contains(t, string(content), "panic: boom in a goroutine")
}

// recoverPanic runs fn and returns what it panicked with.
func recoverPanic(fn func()) (r any) {
	defer func() { r = recover() }()
	fn()
	return nil
}

func TestReportPanic(t *testing.T) {
	var nilMap map[string]int
	cases := []struct {
		name          string
		panicValue    any
		expectedTrace bool
	}{
		{name: "a runtime error is logged with its raw stack trace", panicValue: recoverPanic(func() { nilMap["key"] = 1 }), expectedTrace: true},
		{name: "a usage error is logged without a stack trace", panicValue: "Operation is not found."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			log.SetOutput(&out)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			reportPanic(tc.panicValue)

			assert.Contains(t, out.String(), fmt.Sprint(tc.panicValue))
			if tc.expectedTrace {
				assert.Contains(t, out.String(), "\ngoroutine ", "the trace is written on its own lines")
				assert.NotContains(t, out.String(), `\ngoroutine`, "the trace is not quoted into the message")
			} else {
				assert.NotContains(t, out.String(), "goroutine ")
			}
		})
	}
}
