package action

import (
	"errors"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
)

// TestCleanupInvokesProviderForStorages verifies that storage items are routed
// to the provider's CleanupStorages with the configured retention period, and
// that only items for a registered cloud are processed.
func TestCleanupInvokesProviderForStorages(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})
	cfg.RetentionDays = 42

	err := NewCleanup(cfg).Execute(types.Storages, nil, []types.CloudItem{
		&types.Storage{CloudType: types.AWS, Name: "s1"},
		&types.Storage{CloudType: types.AWS, Name: "s2"},
		&types.Storage{CloudType: types.GCP, Name: "no-provider"},
	})

	assert.NoError(t, err)
	assert.Equal(t, 1, mock.cleanupStorages, "CleanupStorages called once for AWS")
	assert.Equal(t, 42, mock.retentionDays, "configured retention flows to the provider")
	assert.Len(t, mock.storages.Get(types.AWS), 2, "both AWS storages passed")
}

// TestCleanupReturnsErrorOnUnsupportedType exercises the previously panic-only
// path: cleanup only supports storages, so any other item type yields an error.
func TestCleanupReturnsErrorOnUnsupportedType(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := cleanupAction{cfg}.Execute(types.Storages, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS},
	})

	assert.Error(t, err)
	assert.Empty(t, recordedProblems(cfg), "an unsupported type is fatal, not a recorded problem")
}

// TestCleanupRecordsProviderFailure verifies a provider error does not fail the
// action but is recorded in the error log.
func TestCleanupRecordsProviderFailure(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	mock.opErr = []error{errors.New("boom")}
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := cleanupAction{cfg}.Execute(types.Storages, nil, []types.CloudItem{
		&types.Storage{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.Equal(t, []types.Problem{
		{Source: "CLEANUP", Cloud: types.AWS, Message: "failed to clean up storages: boom"},
	}, recordedProblems(cfg))
}

// TestCleanupContinuesWithTheOtherCloudsOnProviderFailure verifies that a
// failing cloud does not stop the cleanup on the other clouds and that only the
// failing cloud is recorded.
func TestCleanupContinuesWithTheOtherCloudsOnProviderFailure(t *testing.T) {
	t.Parallel()
	failing := newMockProvider()
	failing.opErr = []error{errors.New("boom")}
	healthy := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: failing, types.AZURE: healthy})

	err := cleanupAction{cfg}.Execute(types.Storages, nil, []types.CloudItem{
		&types.Storage{CloudType: types.AWS},
		&types.Storage{CloudType: types.AZURE},
	})

	assert.NoError(t, err)
	assert.Equal(t, 1, healthy.cleanupStorages, "the healthy cloud is still cleaned up")
	assert.Equal(t, []types.Problem{
		{Source: "CLEANUP", Cloud: types.AWS, Message: "failed to clean up storages: boom"},
	}, recordedProblems(cfg))
}

// TestCleanupRecordsEveryProviderError verifies each error returned by the
// provider is recorded as a separate problem.
func TestCleanupRecordsEveryProviderError(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	mock.opErr = []error{errors.New("first"), errors.New("second")}
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := cleanupAction{cfg}.Execute(types.Storages, nil, []types.CloudItem{
		&types.Storage{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.ElementsMatch(t, []types.Problem{
		{Source: "CLEANUP", Cloud: types.AWS, Message: "failed to clean up storages: first"},
		{Source: "CLEANUP", Cloud: types.AWS, Message: "failed to clean up storages: second"},
	}, recordedProblems(cfg))
}
