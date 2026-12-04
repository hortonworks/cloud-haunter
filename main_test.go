package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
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

func TestOpenErrorLogTruncatesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	require.NoError(t, os.WriteFile(path, []byte("problem of an earlier run\n"), 0o600))

	file, err := openErrorLog(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, content)
}

func TestOpenErrorLogCreatesMissingDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "dir", "error.log")

	file, err := openErrorLog(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	assert.FileExists(t, path)
}

func TestOpenErrorLogEmptyPathIsAnError(t *testing.T) {
	file, err := openErrorLog("")

	assert.EqualError(t, err, "the error log path is empty")
	assert.Nil(t, file)
}

func TestOpenErrorLogUnwritablePathIsAnError(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))

	file, err := openErrorLog(filepath.Join(blocker, "error.log"))

	assert.Error(t, err)
	assert.Nil(t, file)
}

func TestFinishErrorLogWithProblems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	file, err := openErrorLog(path)
	require.NoError(t, err)
	errorLog := types.NewErrorLog(file)
	errorLog.Add("TERMINATION", types.AWS, errors.New("failed to terminate instances: boom"))

	require.NoError(t, finishErrorLog(errorLog, file, path))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "[TERMINATION] [AWS] failed to terminate instances: boom\n")
	assert.Error(t, file.Close(), "the file is closed")
}

func TestFinishErrorLogWithoutProblems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	file, err := openErrorLog(path)
	require.NoError(t, err)

	require.NoError(t, finishErrorLog(types.NewErrorLog(file), file, path))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, content)
}

func TestFinishErrorLogWriteErrorIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	file, err := openErrorLog(path)
	require.NoError(t, err)
	errorLog := types.NewErrorLog(file)
	require.NoError(t, file.Close())
	errorLog.Add("STOP", types.AWS, errors.New("failed to stop instances: boom"))

	err = finishErrorLog(errorLog, file, path)

	assert.ErrorContains(t, err, "failed to write the error log "+path)
	assert.Len(t, errorLog.Problems(), 1, "the problem is kept even though it could not be written")
}

func TestFinishErrorLogCloseErrorIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	file, err := openErrorLog(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	err = finishErrorLog(types.NewErrorLog(file), file, path)

	assert.ErrorContains(t, err, "failed to close the error log "+path)
}

func TestReportFatalErrorRecordsAndClosesTheErrorLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error.log")
	file, err := openErrorLog(path)
	require.NoError(t, err)
	errorLog := types.NewErrorLog(file)

	reportFatalError(errorLog, file, errors.New("Operation getStacks failed: boom"))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "[MAIN] Operation getStacks failed: boom\n")
	assert.Equal(t, "MAIN", errorLog.Problems()[0].Source)
	assert.Error(t, file.Close(), "the file is closed")
}

func TestReportFatalErrorWithoutErrorLog(t *testing.T) {
	assert.NotPanics(t, func() {
		reportFatalError(nil, nil, errors.New("Failed to open the error log: boom"))
	})
}
