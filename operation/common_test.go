package operation

import (
	"errors"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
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

func TestCollectStacksForwardsPartialStacksWithError(t *testing.T) {
	t.Parallel()
	failure := errors.New("region unreachable")
	provider := &mockProvider{stacks: []*types.Stack{{Name: "stack"}}, err: failure}
	registry := providerRegistry(map[types.CloudType]types.CloudProvider{types.DUMMY: provider})

	itemsChan, errChan := collectStacks(registry, []types.CloudType{types.DUMMY})
	items := wait(itemsChan, errChan, "error message")

	assert.Len(t, items, 1)
	assert.Equal(t, "stack", items[0].GetName())
}

// TestWait drains both channels: items are collected and errors are logged (and
// otherwise ignored). Pre-filling then closing the buffered channels lets wait
// run synchronously and deterministically.
func TestWait(t *testing.T) {
	t.Parallel()
	itemsChan := make(chan []types.CloudItem, 10)
	errChan := make(chan error, 5)
	itemsChan <- []types.CloudItem{types.Instance{Name: "instance"}}
	errChan <- errors.New("some error")
	close(itemsChan)
	close(errChan)

	items := wait(itemsChan, errChan, "error message")

	assert.Equal(t, "instance", items[0].GetName())
}

func TestConvertInstancesToCloudItems(t *testing.T) {
	t.Parallel()
	instances := []*types.Instance{{}}

	items := convertInstancesToCloudItems(instances)

	assert.Equal(t, len(instances), len(items))
}
