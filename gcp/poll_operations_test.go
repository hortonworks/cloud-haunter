package gcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
)

// TestMutationsReportFailedOperations verifies that disk deletion, instance stop and the external IP deletion of a
// stack report an error that GCP only returns inside the finished operation, and also a rejected request.
func TestMutationsReportFailedOperations(t *testing.T) {
	disk := &types.Disk{CloudType: types.GCP, Name: "disk", Metadata: map[string]string{"zone": zoneA}}
	stack := &types.Stack{CloudType: types.GCP, Name: "stack", Region: region, Metadata: map[string]string{"externalIps": "ip"}}
	mutations := []struct {
		name            string
		run             func(p gcpProvider) []error
		expectedRequest string
	}{
		{
			name:            "disk deletion",
			run:             func(p gcpProvider) []error { return p.DeleteDisks(types.NewDiskContainer([]*types.Disk{disk})) },
			expectedRequest: fmt.Sprintf("DELETE /projects/%s/zones/%s/disks/disk", testProject, zoneA),
		},
		{
			name: "instance stop",
			run: func(p gcpProvider) []error {
				return p.StopInstances(types.NewInstanceContainer([]*types.Instance{gcpInstance(zoneA, "vm")}))
			},
			expectedRequest: fmt.Sprintf("POST /projects/%s/zones/%s/instances/vm/stop", testProject, zoneA),
		},
		{
			name:            "external IP deletion of a stack",
			run:             func(p gcpProvider) []error { return p.TerminateStacks(types.NewStackContainer([]*types.Stack{stack})) },
			expectedRequest: fmt.Sprintf("DELETE /projects/%s/regions/%s/addresses/ip", testProject, region),
		},
	}
	outcomes := []struct {
		name            string
		failOperations  bool
		rejectMutations bool
		expectedErrs    int
	}{
		{name: "succeeds"},
		{name: "operation fails", failOperations: true, expectedErrs: 1},
		{name: "request is rejected", rejectMutations: true, expectedErrs: 1},
	}
	for _, mutation := range mutations {
		for _, outcome := range outcomes {
			t.Run(mutation.name+" "+outcome.name, func(t *testing.T) {
				api := &fakeComputeAPI{failOperations: outcome.failOperations, rejectMutations: outcome.rejectMutations}
				provider := newFakeComputeProvider(t, api, false)

				errs := mutation.run(provider)

				assert.Len(t, errs, outcome.expectedErrs)
				assert.Equal(t, []string{mutation.expectedRequest}, api.mutations())
			})
		}
	}
}

// TestMutationsWaitForRunningOperations verifies that a running operation is polled until it is finished.
func TestMutationsWaitForRunningOperations(t *testing.T) {
	api := &fakeComputeAPI{pendingOperations: true, failOperations: true}
	provider := newFakeComputeProvider(t, api, false)
	disk := &types.Disk{CloudType: types.GCP, Name: "disk", Metadata: map[string]string{"zone": zoneA}}

	errs := provider.DeleteDisks(types.NewDiskContainer([]*types.Disk{disk}))

	assert.Len(t, errs, 1, "the error of the finished operation is reported")
	assert.Equal(t, []string{"GET /projects/" + testProject + "/zones/" + zoneA + "/operations/operation"},
		api.recorded(func(r string) bool { return strings.Contains(r, "/operations/") }))
}
