package action

import (
	"errors"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
)

// TestStopRoutesInstancesAndDatabases verifies that stoppable items are grouped
// by kind and dispatched to the matching provider method, while items that
// cannot be stopped are ignored. stop asserts item.(*types.Instance), so the
// items must be pointers. It also exercises the public NewStop constructor.
func TestStopRoutesInstancesAndDatabases(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := NewStop(cfg).Execute(types.Instances, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS, Name: "i1"},
		&types.Instance{CloudType: types.AWS, Name: "i2"},
		&types.Database{CloudType: types.AWS, Name: "db1"},
		&types.Stack{CloudType: types.AWS, Name: "not-stoppable"},
	})

	assert.NoError(t, err)
	assert.Equal(t, 1, mock.stopInstances, "StopInstances called once for the cloud")
	assert.Equal(t, 1, mock.stopDatabases, "StopDatabases called once for the cloud")
	assert.Len(t, mock.instances.Get(types.AWS), 2, "both instances passed")
	assert.Len(t, mock.databases.Get(types.AWS), 1, "the database passed")
}

// TestStopMultipleClouds verifies each cloud's provider is invoked for its own
// instances.
func TestStopMultipleClouds(t *testing.T) {
	t.Parallel()
	aws := newMockProvider()
	gcp := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: aws, types.GCP: gcp})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS},
		&types.Instance{CloudType: types.GCP},
	})

	assert.NoError(t, err)
	assert.Equal(t, 1, aws.stopInstances)
	assert.Equal(t, 1, gcp.stopInstances)
}

// TestStopIgnoresNonStoppableItems verifies no provider call is made when no
// item is an instance or database.
func TestStopIgnoresNonStoppableItems(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Stack{CloudType: types.AWS},
		&types.Disk{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.Equal(t, 0, mock.stopInstances)
	assert.Equal(t, 0, mock.stopDatabases)
}

// TestStopRecordsProviderFailure verifies a provider error does not fail the
// action but is recorded in the error log.
func TestStopRecordsProviderFailure(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	mock.opErr = []error{errors.New("boom")}
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.Equal(t, []types.Problem{
		{Source: "STOP", Cloud: types.AWS, Message: "failed to stop instances: boom"},
	}, recordedProblems(cfg))
}

// TestStopRecordsDatabaseProviderFailure covers the database branch of the
// provider-error path (distinct goroutine from instances).
func TestStopRecordsDatabaseProviderFailure(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	mock.opErr = []error{errors.New("boom")}
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Database{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.Equal(t, []types.Problem{
		{Source: "STOP", Cloud: types.AWS, Message: "failed to stop databases: boom"},
	}, recordedProblems(cfg))
}

// TestStopContinuesWithTheOtherCloudsOnProviderFailure verifies that a failing
// cloud does not stop the other clouds' instances and databases from being
// stopped, and that only the failing cloud is recorded.
func TestStopContinuesWithTheOtherCloudsOnProviderFailure(t *testing.T) {
	t.Parallel()
	failing := newMockProvider()
	failing.opErr = []error{errors.New("boom")}
	healthy := newMockProvider()
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: failing, types.GCP: healthy})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS},
		&types.Instance{CloudType: types.GCP},
		&types.Database{CloudType: types.GCP},
	})

	assert.NoError(t, err)
	assert.Equal(t, 1, healthy.stopInstances, "the healthy cloud's instances are still stopped")
	assert.Equal(t, 1, healthy.stopDatabases, "the healthy cloud's databases are still stopped")
	assert.Equal(t, []types.Problem{
		{Source: "STOP", Cloud: types.AWS, Message: "failed to stop instances: boom"},
	}, recordedProblems(cfg))
}

// TestStopRecordsEveryProviderError verifies each error returned by the
// provider is recorded as a separate problem.
func TestStopRecordsEveryProviderError(t *testing.T) {
	t.Parallel()
	mock := newMockProvider()
	mock.opErr = []error{errors.New("first"), errors.New("second")}
	cfg := providerCfg(map[types.CloudType]*mockProvider{types.AWS: mock})

	err := stopAction{cfg}.Execute(types.Instances, nil, []types.CloudItem{
		&types.Instance{CloudType: types.AWS},
	})

	assert.NoError(t, err)
	assert.ElementsMatch(t, []types.Problem{
		{Source: "STOP", Cloud: types.AWS, Message: "failed to stop instances: first"},
		{Source: "STOP", Cloud: types.AWS, Message: "failed to stop instances: second"},
	}, recordedProblems(cfg))
}
