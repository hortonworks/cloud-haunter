package operation

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollect(t *testing.T) {
	t.Parallel()
	clouds := []types.CloudType{types.DUMMY}
	getter := func(p types.CloudProvider) (i []types.CloudItem, e error) {
		return []types.CloudItem{types.Instance{Name: "instance"}}, nil
	}

	registry := providerRegistry(map[types.CloudType]types.CloudProvider{types.DUMMY: &mockProvider{}})
	itemsChan, _ := collect(registry, clouds, getter)

	items := [][]types.CloudItem{
		<-itemsChan,
		<-itemsChan,
	}

	assert.Equal(t, "instance", items[0][0].GetName())
}

func TestCollectForwardsPartialItemsWithError(t *testing.T) {
	t.Parallel()
	clouds := []types.CloudType{types.DUMMY}
	failure := errors.New("region unreachable")
	getter := func(p types.CloudProvider) ([]types.CloudItem, error) {
		return []types.CloudItem{types.Instance{Name: "instance"}}, failure
	}

	registry := providerRegistry(map[types.CloudType]types.CloudProvider{types.DUMMY: &mockProvider{}})
	itemsChan, errChan := collect(registry, clouds, getter)

	items := <-itemsChan
	assert.Equal(t, "instance", items[0].GetName())
	assert.ErrorIs(t, <-errChan, failure)
}

func TestCollectStacksKeepsPartialStacks(t *testing.T) {
	t.Parallel()
	failure := fmt.Errorf("%w: region unreachable", types.ErrPartialResult)
	provider := &mockProvider{stacks: []*types.Stack{{Name: "stack"}}, err: failure}
	registry := providerRegistry(map[types.CloudType]types.CloudProvider{types.DUMMY: provider})

	errorLog := types.NewErrorLog(&bytes.Buffer{})
	itemsChan, errChan := collectStacks(registry, []types.CloudType{types.DUMMY})
	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, "stack", items[0].GetName())
	assert.Len(t, errorLog.Problems(), 1, "the partial result is recorded")
}

func TestCollectStacksFailsOnStacksWithError(t *testing.T) {
	t.Parallel()
	failure := errors.New("access denied")
	provider := &mockProvider{stacks: []*types.Stack{{Name: "stack"}}, err: failure}
	registry := providerRegistry(map[types.CloudType]types.CloudProvider{types.DUMMY: provider})

	errorLog := types.NewErrorLog(&bytes.Buffer{})
	itemsChan, errChan := collectStacks(registry, []types.CloudType{types.DUMMY})
	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.ErrorIs(t, err, failure)
	assert.Nil(t, items, "items returned with an error that is not a partial result are not used")
	assert.Empty(t, errorLog.Problems(), "a hard failure is returned, not recorded")
}

// TestWait drains both channels and returns the collected items. Pre-filling then
// closing the buffered channels lets wait run synchronously and deterministically.
func TestWait(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errorLog := types.NewErrorLog(&bytes.Buffer{})
	errChan := make(chan error, 5)
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance-1"}}
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance-2"}}
	close(itemsChan)
	close(errChan)

	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.NoError(t, err)
	assert.Len(t, items, 2)
	assert.Empty(t, errorLog.Problems())
}

// TestWaitReturnsEveryProviderError verifies that wait drains both channels and
// returns every provider error, and no items, so the caller cannot act on a partial
// inventory.
func TestWaitReturnsEveryProviderError(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errorLog := types.NewErrorLog(&bytes.Buffer{})
	errChan := make(chan error, 5)
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance"}}
	errChan <- errors.New("first error")
	errChan <- errors.New("second error")
	close(itemsChan)
	close(errChan)

	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.ErrorContains(t, err, "error message")
	assert.ErrorContains(t, err, "first error")
	assert.ErrorContains(t, err, "second error")
	assert.Nil(t, items)
	assert.Empty(t, errorLog.Problems(), "a hard failure is returned, not recorded")
}

// TestWaitDoesNotRecordUnsupportedProviders verifies that a provider which does not support the operation is not
// reported as a problem.
func TestWaitDoesNotRecordUnsupportedProviders(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errorLog := types.NewErrorLog(&bytes.Buffer{})
	errChan := make(chan error, 5)
	errChan <- fmt.Errorf("[AZURE] getting disks: %w", types.ErrNotSupported)
	close(itemsChan)
	close(errChan)

	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.NoError(t, err)
	assert.Empty(t, items)
	assert.Empty(t, errorLog.Problems())
}

// TestWaitKeepsPartialResults verifies that a partial result error is logged and recorded, and the items are kept.
func TestWaitKeepsPartialResults(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errorLog := types.NewErrorLog(&bytes.Buffer{})
	errChan := make(chan error, 5)
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance"}}
	errChan <- fmt.Errorf("[AWS] %w: region unreachable", types.ErrPartialResult)
	close(itemsChan)
	close(errChan)

	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.NoError(t, err)
	assert.Len(t, items, 1)
	problems := errorLog.Problems()
	require.Len(t, problems, 1)
	assert.Equal(t, "OPERATION", problems[0].Source)
	assert.Empty(t, problems[0].Cloud, "the cloud is already named in the message")
	assert.Equal(t, "error message, continuing with the partial result: [AWS] partial result: region unreachable", problems[0].Message)
}

// TestWaitFailsOnPartialAndFailedProviders verifies that a partial result does not hide another provider's failure,
// and that the partial result is still recorded.
func TestWaitFailsOnPartialAndFailedProviders(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errorLog := types.NewErrorLog(&bytes.Buffer{})
	errChan := make(chan error, 5)
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance"}}
	errChan <- fmt.Errorf("[AWS] %w: region unreachable", types.ErrPartialResult)
	errChan <- errors.New("[GCP] access denied")
	close(itemsChan)
	close(errChan)

	items, err := wait(itemsChan, errChan, "error message", errorLog)

	assert.ErrorContains(t, err, "[GCP] access denied")
	assert.NotContains(t, err.Error(), "region unreachable", "the partial result error is recorded, not returned")
	assert.Nil(t, items)
	problems := errorLog.Problems()
	require.Len(t, problems, 1, "only the partial result is recorded, the hard failure is returned")
	assert.Equal(t, "OPERATION", problems[0].Source)
	assert.Contains(t, problems[0].Message, "[AWS] partial result: region unreachable")
}

func TestConvertInstancesToCloudItems(t *testing.T) {
	t.Parallel()
	instances := []*types.Instance{{}}

	items := convertInstancesToCloudItems(instances)

	assert.Equal(t, len(instances), len(items))
}

func TestWithCloudPrefix(t *testing.T) {
	t.Parallel()
	assert.EqualError(t, withCloudPrefix(types.AWS, errors.New("AccessDenied")), "[AWS] AccessDenied")
	assert.EqualError(t, withCloudPrefix(types.AZURE, errors.New("[AZURE] Getting disks: not supported")), "[AZURE] Getting disks: not supported")
	assert.ErrorIs(t, withCloudPrefix(types.AWS, types.ErrNotSupported), types.ErrNotSupported)
}
