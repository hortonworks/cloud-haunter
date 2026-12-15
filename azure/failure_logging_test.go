package azure

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v8"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureLog sends the log to a buffer for the duration of the test. Read it only after the code under test returned.
func captureLog(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

// scaleSetListingTransport lists no VMs and one scale set, whose VM listing always fails with 403.
type scaleSetListingTransport struct {
	mu                sync.Mutex
	scaleSetVMListing int
}

func (t *scaleSetListingTransport) Do(req *http.Request) (*http.Response, error) {
	body := `{"value": []}`
	status := http.StatusOK
	switch {
	case strings.HasSuffix(req.URL.Path, "/virtualMachineScaleSets/ss/virtualMachines"):
		t.mu.Lock()
		t.scaleSetVMListing++
		t.mu.Unlock()
		status = http.StatusForbidden
		body = `{"error": {"code": "AuthorizationFailed", "message": "forbidden"}}`
	case strings.HasSuffix(req.URL.Path, "/virtualMachineScaleSets"):
		body = `{"value": [{"id": "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/ss", "name": "ss"}]}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (t *scaleSetListingTransport) listings() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scaleSetVMListing
}

// TestGetInstancesStopsListingAFailingScaleSet verifies that a scale set whose VMs can't be listed is given up after
// the failed page, instead of retrying the same page forever.
func TestGetInstancesStopsListingAFailingScaleSet(t *testing.T) {
	transport := &scaleSetListingTransport{}
	options := &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}}
	credential := &azfake.TokenCredential{}
	vmClient, err := armcompute.NewVirtualMachinesClient("sub", credential, options)
	require.NoError(t, err)
	scaleSetClient, err := armcompute.NewVirtualMachineScaleSetsClient("sub", credential, options)
	require.NoError(t, err)
	scaleSetVMClient, err := armcompute.NewVirtualMachineScaleSetVMsClient("sub", credential, options)
	require.NoError(t, err)
	rgClient, err := armresources.NewResourceGroupsClient("sub", credential, options)
	require.NoError(t, err)
	provider := azureProvider{vmClient: vmClient, vmScaleSetClient: scaleSetClient, vmScaleSetVMClient: scaleSetVMClient, rgClient: rgClient}

	done := make(chan []*types.Instance)
	go func() {
		instances, _ := provider.GetInstances()
		done <- instances
	}()

	select {
	case instances := <-done:
		assert.Empty(t, instances)
		assert.Equal(t, 1, transport.listings())
	case <-time.After(5 * time.Second):
		t.Fatalf("GetInstances did not return, the scale set VMs were listed %d times", transport.listings())
	}
}

type failingVMClient struct{ err error }

func (c failingVMClient) BeginDelete(context.Context, string, string, *armcompute.VirtualMachinesClientBeginDeleteOptions) (*runtime.Poller[armcompute.VirtualMachinesClientDeleteResponse], error) {
	return nil, c.err
}

func (c failingVMClient) BeginDeallocate(context.Context, string, string, *armcompute.VirtualMachinesClientBeginDeallocateOptions) (*runtime.Poller[armcompute.VirtualMachinesClientDeallocateResponse], error) {
	return nil, c.err
}

// TestInstanceFailuresNameTheInstance verifies that failed termination and stop requests are returned naming the
// instance and its resource group, keeping the cause.
func TestInstanceFailuresNameTheInstance(t *testing.T) {
	logged := captureLog(t)
	cause := errors.New("request failed")
	client := failingVMClient{err: cause}
	instances := []*types.Instance{{CloudType: types.AZURE, Name: "vm-1", Metadata: map[string]string{ResourceGroupName: "rg"}}}

	terminateErrs := terminateInstances(client, instances, false)
	stopErrs := stopInstances(client, fakeScaleSetVMDeallocateClient{&deallocateRecorder{}}, instances, false)

	require.Len(t, terminateErrs, 1)
	assert.EqualError(t, terminateErrs[0], "failed to terminate instance vm-1 in resource group rg: request failed")
	assert.ErrorIs(t, terminateErrs[0], cause)
	require.Len(t, stopErrs, 1)
	assert.EqualError(t, stopErrs[0], "failed to stop instance vm-1 in resource group rg: request failed")
	assert.ErrorIs(t, stopErrs[0], cause)
	assert.Contains(t, logged.String(), `level=error msg="[AZURE] failed to stop instance vm-1 in resource group rg: request failed"`,
		"the stop failure is logged when it happens")
}
