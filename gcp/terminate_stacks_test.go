package gcp

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
)

// delayedComputeAPI is a fakeComputeAPI that answers the deletion of one instance later than the other requests.
type delayedComputeAPI struct {
	*fakeComputeAPI
	delayedInstance string
	delay           time.Duration
}

func (d delayedComputeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/instances/"+d.delayedInstance) {
		time.Sleep(d.delay)
	}
	d.fakeComputeAPI.ServeHTTP(w, r)
}

// TestTerminateStacksReportsEveryFailedInstanceDeletion verifies that when the instances of a stack fail to be
// deleted at different times, every failure is reported without a panic and the network is not deleted.
func TestTerminateStacksReportsEveryFailedInstanceDeletion(t *testing.T) {
	api := &fakeComputeAPI{failOperations: true}
	provider := newFakeComputeProvider(t, delayedComputeAPI{fakeComputeAPI: api, delayedInstance: "slow", delay: 100 * time.Millisecond}, false)
	stack := &types.Stack{CloudType: types.GCP, Name: "stack", Region: region, Metadata: map[string]string{
		"zone":      zoneA,
		"instances": "fast,slow",
		"network":   "network",
		"firewall":  "firewall",
		"subnets":   "subnet",
	}}

	errs := provider.TerminateStacks(types.NewStackContainer([]*types.Stack{stack}))

	assert.Len(t, errs, 2)
	assert.Equal(t, []string{deleteInstance(zoneA, "fast"), deleteInstance(zoneA, "slow")}, api.mutations(),
		"the network related resources are not deleted")
}
