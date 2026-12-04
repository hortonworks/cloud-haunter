package types

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fixedTime = time.Date(2026, 12, 3, 10, 15, 4, 0, time.FixedZone("CET", 3600))

func newTestErrorLog(out *bytes.Buffer) *ErrorLog {
	errorLog := NewErrorLog(out)
	errorLog.now = func() time.Time { return fixedTime }
	return errorLog
}

func TestErrorLogAddWritesLineWithCloud(t *testing.T) {
	out := &bytes.Buffer{}
	errorLog := newTestErrorLog(out)

	errorLog.Add("TERMINATION", AWS, errors.New("failed to terminate stacks: boom"))

	assert.Equal(t, "2026-12-03T09:15:04Z [TERMINATION] [AWS] failed to terminate stacks: boom\n", out.String())
	assert.Equal(t, []Problem{{
		Time:    fixedTime.UTC(),
		Source:  "TERMINATION",
		Cloud:   AWS,
		Message: "failed to terminate stacks: boom",
	}}, errorLog.Problems())
	assert.NoError(t, errorLog.Err())
}

func TestErrorLogAddWritesLineWithoutCloud(t *testing.T) {
	out := &bytes.Buffer{}
	errorLog := newTestErrorLog(out)

	errorLog.Add("MAIN", "", errors.New("Operation getStacks failed: boom"))
	errorLog.Add("NOTIFICATION", "", errors.New("slack failed to send the message: boom"))

	assert.Equal(t,
		"2026-12-03T09:15:04Z [MAIN] Operation getStacks failed: boom\n"+
			"2026-12-03T09:15:04Z [NOTIFICATION] slack failed to send the message: boom\n",
		out.String())
	assert.Len(t, errorLog.Problems(), 2)
}

func TestErrorLogAddFlattensNewlines(t *testing.T) {
	out := &bytes.Buffer{}
	errorLog := newTestErrorLog(out)

	errorLog.Add("CLEANUP", GCP, errors.Join(errors.New("first"), errors.New("second\r\nthird")))

	assert.Equal(t, "2026-12-03T09:15:04Z [CLEANUP] [GCP] first; second; third\n", out.String())
	assert.Equal(t, "first\nsecond\r\nthird", errorLog.Problems()[0].Message, "the stored message is kept as is")
}

func TestErrorLogAddIgnoresNilError(t *testing.T) {
	out := &bytes.Buffer{}
	errorLog := newTestErrorLog(out)

	errorLog.Add("STOP", AWS, nil)

	assert.Empty(t, out.String())
	assert.Empty(t, errorLog.Problems())
}

func TestErrorLogProblemsReturnsCopy(t *testing.T) {
	errorLog := newTestErrorLog(&bytes.Buffer{})
	errorLog.Add("STOP", AWS, errors.New("boom"))

	problems := errorLog.Problems()
	problems[0].Message = "changed"
	_ = append(problems, Problem{Source: "EXTRA"})

	assert.Equal(t, []Problem{{Time: fixedTime.UTC(), Source: "STOP", Cloud: AWS, Message: "boom"}}, errorLog.Problems())
}

func TestErrorLogConcurrentAdd(t *testing.T) {
	out := &bytes.Buffer{}
	errorLog := NewErrorLog(out)
	const goroutines = 10

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errorLog.Add("TERMINATION", AWS, fmt.Errorf("problem %d", i))
		}(i)
	}
	wg.Wait()

	assert.Len(t, errorLog.Problems(), goroutines)
	assert.Len(t, bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte("\n")), goroutines)
	assert.NoError(t, errorLog.Err())
}

type failingWriter struct {
	calls int
}

func (w *failingWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, fmt.Errorf("write error %d", w.calls)
}

func TestErrorLogKeepsFirstWriteError(t *testing.T) {
	errorLog := NewErrorLog(&failingWriter{})

	errorLog.Add("STOP", AWS, errors.New("first"))
	errorLog.Add("STOP", GCP, errors.New("second"))

	require.EqualError(t, errorLog.Err(), "write error 1")
	problems := errorLog.Problems()
	require.Len(t, problems, 2)
	assert.Equal(t, "first", problems[0].Message)
	assert.Equal(t, "second", problems[1].Message)
}

func TestFormatProblem(t *testing.T) {
	assert.Equal(t, "2026-12-03T09:15:04Z [OPERATION] [GET_STACKS] Failed to collect stacks: [AWS] boom",
		FormatProblem(Problem{Time: fixedTime, Source: "OPERATION", Message: "[GET_STACKS] Failed to collect stacks: [AWS] boom"}))
}
