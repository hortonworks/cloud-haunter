package gcp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"
)

// captureLog sends the log to a buffer for the duration of the test. Read it only after the code under test returned.
func captureLog(t *testing.T) *bytes.Buffer {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

// forbiddenAPI answers every request with 403, which the clients don't retry, and records the requests.
type forbiddenAPI struct {
	mu       sync.Mutex
	requests []string
}

func (f *forbiddenAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error": {"code": 403, "message": "forbidden"}}`))
}

func (f *forbiddenAPI) recordedRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func newForbiddenStorageProvider(t *testing.T, api *forbiddenAPI) gcpProvider {
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	storageClient, err := storage.NewClient(context.Background(),
		option.WithEndpoint(server.URL+"/storage/v1/"), option.WithoutAuthentication(), option.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = storageClient.Close() })
	return gcpProvider{cfg: &config.Config{}, projectID: testProject, storageClient: storageClient}
}

// TestGetStoragesReturnsListingFailure verifies that a failed bucket listing is returned naming the project, instead
// of an incomplete list without an error.
func TestGetStoragesReturnsListingFailure(t *testing.T) {
	provider := newForbiddenStorageProvider(t, &forbiddenAPI{})

	storages, err := provider.GetStorages()

	assert.Nil(t, storages)
	assert.ErrorContains(t, err, "[GCP] failed to list the buckets of project "+testProject+": ")
	assert.ErrorContains(t, err, "forbidden")
}

// TestCleanupStoragesListingFailureSkipsTheBucket verifies that a bucket whose objects can't be listed is reported
// naming the bucket, and that neither its objects nor the bucket itself are deleted.
func TestCleanupStoragesListingFailureSkipsTheBucket(t *testing.T) {
	api := &forbiddenAPI{}
	provider := newForbiddenStorageProvider(t, api)
	old := time.Now().AddDate(0, 0, -10)
	storages := []*types.Storage{{CloudType: types.GCP, Name: "bucket", Region: "region", Created: old}}

	errs := provider.CleanupStorages(types.NewStorageContainer(storages), 5)

	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "failed to clean up bucket bucket, its objects could not be listed: ")
	for _, request := range api.recordedRequests() {
		assert.False(t, strings.HasPrefix(request, http.MethodDelete), "unexpected deletion: %s", request)
	}
}

// TestStopDatabasesFailureNamesTheDatabase verifies that a failed database stop is logged when it happens and returned,
// naming the database.
func TestStopDatabasesFailureNamesTheDatabase(t *testing.T) {
	logged := captureLog(t)
	server := httptest.NewServer(&forbiddenAPI{})
	t.Cleanup(server.Close)
	sqlClient, err := sqladmin.NewService(context.Background(),
		option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication(), option.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	provider := gcpProvider{cfg: &config.Config{}, projectID: testProject, sqlClient: sqlClient}
	databases := []*types.Database{{CloudType: types.GCP, Name: "db-1"}}

	errs := provider.StopDatabases(types.NewDatabaseContainer(databases))

	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "failed to stop database db-1: ")
	assert.ErrorContains(t, errs[0], "forbidden")
	assert.Contains(t, logged.String(), `level=error msg="[GCP] failed to stop database db-1: `)
}

// TestDeleteDatabasesFailureNamesTheDatabase verifies that a failed database deletion is returned naming the database.
func TestDeleteDatabasesFailureNamesTheDatabase(t *testing.T) {
	server := httptest.NewServer(&forbiddenAPI{})
	t.Cleanup(server.Close)
	sqlClient, err := sqladmin.NewService(context.Background(),
		option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication(), option.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	provider := gcpProvider{cfg: &config.Config{}, projectID: testProject, sqlClient: sqlClient}
	databases := []*types.Database{{CloudType: types.GCP, Name: "db-1"}}

	errs := provider.DeleteDatabases(types.NewDatabaseContainer(databases))

	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "failed to delete database db-1: ")
	assert.ErrorContains(t, errs[0], "forbidden")
}

// TestComputeFailuresNameTheResource verifies that failed disk deletions and instance stops, whose cause is a polling
// error without the resource, are returned naming the resource and its zone.
func TestComputeFailuresNameTheResource(t *testing.T) {
	provider := newFakeComputeProvider(t, &fakeComputeAPI{failOperations: true}, false)
	disks := []*types.Disk{{CloudType: types.GCP, Name: "disk-1", Metadata: map[string]string{"zone": zoneA}}}
	instances := []*types.Instance{gcpInstance(zoneA, "instance-1")}

	diskErrs := provider.DeleteDisks(types.NewDiskContainer(disks))
	stopErrs := provider.StopInstances(types.NewInstanceContainer(instances))

	require.Len(t, diskErrs, 1)
	assert.ErrorContains(t, diskErrs[0], "failed to delete disk disk-1 in zone "+zoneA+": ")
	require.Len(t, stopErrs, 1)
	assert.ErrorContains(t, stopErrs[0], "failed to stop instance instance-1 in zone "+zoneA+": ")
}
