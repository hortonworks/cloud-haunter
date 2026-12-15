package aws

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/rds"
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

// failingAsgClient fails the ASG lookup of every chunk that contains failLookupFor, and the suspension of failSuspendOf.
type failingAsgClient struct {
	mockAsgClient
	failLookupFor string
	failSuspendOf string
}

func (t failingAsgClient) DescribeAutoScalingInstances(input *autoscaling.DescribeAutoScalingInstancesInput) (*autoscaling.DescribeAutoScalingInstancesOutput, error) {
	if t.failLookupFor != "" && containsID(input.InstanceIds, aws.String(t.failLookupFor)) {
		t.operationChannel <- "DescribeAutoScalingInstances:failed"
		return nil, errors.New("lookup failed")
	}
	return t.mockAsgClient.DescribeAutoScalingInstances(input)
}

func (t failingAsgClient) SuspendProcesses(input *autoscaling.ScalingProcessQuery) (*autoscaling.SuspendProcessesOutput, error) {
	if aws.StringValue(input.AutoScalingGroupName) == t.failSuspendOf {
		t.operationChannel <- "SuspendProcesses:failed"
		return nil, errors.New("suspend failed")
	}
	return t.mockAsgClient.SuspendProcesses(input)
}

// TestStopInstancesFailedAsgLookupSkipsOnlyItsChunk verifies that a failed ASG lookup is returned naming the instances
// and the region, that the instances of that chunk are not stopped, and that the next chunk is still stopped.
func TestStopInstancesFailedAsgLookupSkipsOnlyItsChunk(t *testing.T) {
	operationChannel := make(chan string)
	ec2Clients := map[string]ec2Client{"region": mockEc2Client{operationChannel: operationChannel}}
	asgClients := map[string]autoScalingClient{"region": failingAsgClient{
		mockAsgClient: mockAsgClient{operationChannel: operationChannel},
		failLookupFor: "i-0",
	}}
	var instances []*types.Instance
	for i := 0; i <= awsBulkOperationSize; i++ {
		instances = append(instances, &types.Instance{CloudType: types.AWS, ID: fmt.Sprintf("i-%d", i), Name: fmt.Sprintf("name-%d", i), Region: "region"})
	}
	lastID := fmt.Sprintf("i-%d", awsBulkOperationSize)

	var errs []error
	operations := recordOperations(operationChannel, func() {
		errs = stopInstances(testCfg(), ec2Clients, asgClients, instances)
	})

	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "failed to stop instances i-0:name-0, i-1:name-1,")
	assert.ErrorContains(t, errs[0], "in region region, their auto scaling groups could not be looked up: lookup failed")
	assert.Equal(t, []string{"DescribeAutoScalingInstances:failed", "DescribeAutoScalingInstances:" + lastID, "StopInstances:" + lastID}, operations)
}

// TestStopInstancesFailedAsgSuspensionIsReturned verifies that an instance whose ASG can't be suspended is not stopped,
// and that the failure is returned naming the instance, the ASG and the region.
func TestStopInstancesFailedAsgSuspensionIsReturned(t *testing.T) {
	operationChannel := make(chan string)
	ec2Clients := map[string]ec2Client{"region": mockEc2Client{operationChannel: operationChannel}}
	asgClients := map[string]autoScalingClient{"region": failingAsgClient{
		mockAsgClient: mockAsgClient{asgByInstanceID: map[string]string{"i-asg": "asg-1"}, operationChannel: operationChannel},
		failSuspendOf: "asg-1",
	}}
	instances := []*types.Instance{
		{CloudType: types.AWS, ID: "i-asg", Name: "asg-member", Region: "region"},
		{CloudType: types.AWS, ID: "i-plain", Region: "region"},
	}

	var errs []error
	operations := recordOperations(operationChannel, func() {
		errs = stopInstances(testCfg(), ec2Clients, asgClients, instances)
	})

	require.Len(t, errs, 1)
	assert.EqualError(t, errs[0], "failed to stop instance i-asg:asg-member in region region, its auto scaling group asg-1 could not be suspended: suspend failed")
	assert.Equal(t, []string{"DescribeAutoScalingInstances:i-asg,i-plain", "SuspendProcesses:failed", "StopInstances:i-plain"}, operations)
}

// failingEc2Client fails the EC2 calls of a stop, a volume deletion and an image deletion.
type failingEc2Client struct {
	mockEc2Client
	err error
}

func (t failingEc2Client) StopInstances(*ec2.StopInstancesInput) (*ec2.StopInstancesOutput, error) {
	return nil, t.err
}

func (t failingEc2Client) TerminateInstances(*ec2.TerminateInstancesInput) (*ec2.TerminateInstancesOutput, error) {
	return nil, t.err
}

func (t failingEc2Client) DetachVolume(*ec2.DetachVolumeInput) (*ec2.VolumeAttachment, error) {
	return nil, t.err
}

func (t failingEc2Client) DeleteVolume(input *ec2.DeleteVolumeInput) (*ec2.DeleteVolumeOutput, error) {
	t.operationChannel <- "DeleteVolume:" + *input.VolumeId
	return nil, t.err
}

func (t failingEc2Client) DeregisterImage(*ec2.DeregisterImageInput) (*ec2.DeregisterImageOutput, error) {
	return nil, t.err
}

// TestStopInstancesFailuresNameTheInstances verifies that failed stop and spot termination requests are logged when
// they happen and returned, naming the instances and the region and keeping the cause.
func TestStopInstancesFailuresNameTheInstances(t *testing.T) {
	logged := captureLog(t)
	cause := errors.New("request failed")
	operationChannel := make(chan string)
	ec2Clients := map[string]ec2Client{"region": failingEc2Client{mockEc2Client: mockEc2Client{operationChannel: operationChannel}, err: cause}}
	asgClients := map[string]autoScalingClient{"region": mockAsgClient{operationChannel: operationChannel}}
	instances := []*types.Instance{
		{CloudType: types.AWS, ID: "i-plain", Name: "plain", Region: "region"},
		{CloudType: types.AWS, ID: "i-spot", Name: "spot", Region: "region", Ephemeral: true},
	}

	var errs []error
	recordOperations(operationChannel, func() {
		errs = stopInstances(testCfg(), ec2Clients, asgClients, instances)
	})

	require.Len(t, errs, 2)
	assert.EqualError(t, errs[0], "failed to stop instances i-plain:plain in region region: request failed")
	assert.EqualError(t, errs[1], "failed to terminate spot instances i-spot:spot in region region: request failed")
	assert.ErrorIs(t, errs[0], cause)
	assert.Contains(t, logged.String(), `level=error msg="[AWS] failed to stop instances i-plain:plain in region region: request failed"`)
	assert.Contains(t, logged.String(), `level=error msg="[AWS] failed to terminate spot instances i-spot:spot in region region: request failed"`)
}

// TestDeleteVolumesFailures verifies that a volume that can't be detached is reported and not deleted, and that a
// failed deletion is returned naming the volume and the region.
func TestDeleteVolumesFailures(t *testing.T) {
	cause := errors.New("request failed")
	cases := []struct {
		name               string
		state              types.State
		expectedErr        string
		expectedOperations []string
	}{
		{name: "detach fails", state: types.InUse, expectedErr: "failed to delete volume disk:vol-1 in region region, it could not be detached: request failed"},
		{name: "delete fails", state: types.Unused, expectedErr: "failed to delete volume disk:vol-1 in region region: request failed",
			expectedOperations: []string{"DeleteVolume:vol-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			operationChannel := make(chan string)
			clients := map[string]ec2Client{"region": failingEc2Client{mockEc2Client: mockEc2Client{operationChannel: operationChannel}, err: cause}}
			volumes := []*types.Disk{{CloudType: types.AWS, ID: "vol-1", Name: "disk", Region: "region", State: tc.state}}

			var errs []error
			operations := recordOperations(operationChannel, func() {
				errs = deleteVolumes(testCfg(), types.AWS, clients, volumes)
			})

			require.Len(t, errs, 1)
			assert.EqualError(t, errs[0], tc.expectedErr)
			assert.ErrorIs(t, errs[0], cause)
			assert.Equal(t, tc.expectedOperations, operations)
			assert.Contains(t, logged.String(), "level=error", "the failure is logged when it happens")
		})
	}
}

// TestDeleteImagesFailureKeepsTheCause verifies that a failed image deletion names the image and the region, and
// keeps the cause instead of only the image ID.
func TestDeleteImagesFailureKeepsTheCause(t *testing.T) {
	cause := errors.New("image in use")
	clients := map[string]ec2Client{"region": failingEc2Client{mockEc2Client: mockEc2Client{operationChannel: make(chan string, 10)}, err: cause}}
	images := []*types.Image{{CloudType: types.AWS, ID: "ami-1", Name: "image", Region: "region"}}

	errs := deleteImages(testCfg(), types.AWS, clients, images)

	require.Len(t, errs, 1)
	assert.EqualError(t, errs[0], "failed to delete image image:ami-1 in region region: image in use")
	assert.ErrorIs(t, errs[0], cause)
}

// rdsClientWithDatabases lists the given databases and fails to list the tags of the ones in failTagsOf.
type rdsClientWithDatabases struct {
	mockRdsClient
	databases  []*rds.DBInstance
	failTagsOf string
}

func (t rdsClientWithDatabases) DescribeDBInstances(*rds.DescribeDBInstancesInput) (*rds.DescribeDBInstancesOutput, error) {
	return &rds.DescribeDBInstancesOutput{DBInstances: t.databases}, nil
}

func (t rdsClientWithDatabases) ListTagsForResource(input *rds.ListTagsForResourceInput) (*rds.ListTagsForResourceOutput, error) {
	if strings.HasSuffix(aws.StringValue(input.ResourceName), t.failTagsOf) {
		return nil, errors.New("tags failed")
	}
	return &rds.ListTagsForResourceOutput{}, nil
}

func newTestDBInstance(identifier string) *rds.DBInstance {
	// no DBName: it is only set when the database was created with an initial database
	return &rds.DBInstance{
		DBInstanceArn:        aws.String("arn:aws:rds:region:account:db:" + identifier),
		DBInstanceIdentifier: aws.String(identifier),
		DbiResourceId:        aws.String("id-" + identifier),
		DBInstanceClass:      aws.String("db.t3.micro"),
		DBInstanceStatus:     aws.String("stopped"),
		AvailabilityZone:     aws.String("eu-central-1a"),
	}
}

// TestGetDatabasesSkipsDatabaseWithoutTags verifies that a database whose tags can't be listed doesn't crash the
// listing (it has no DBName) and is skipped, because without its tags its ignore label is unknown.
func TestGetDatabasesSkipsDatabaseWithoutTags(t *testing.T) {
	rdsClients := map[string]rdsClient{"eu-central-1": rdsClientWithDatabases{
		databases:  []*rds.DBInstance{newTestDBInstance("db-no-tags"), newTestDBInstance("db-ok")},
		failTagsOf: "db-no-tags",
	}}

	databases, err := getDatabases(testCfg(), types.AWS, rdsClients, map[string]cloudTrailClient{})

	require.NoError(t, err)
	require.Len(t, databases, 1)
	assert.Equal(t, "db-ok", databases[0].Name)
}

// TestCleanupStoragesListingFailureNamesTheBucket verifies that a bucket whose objects can't be listed is reported
// naming the bucket and the region, keeping the cause.
func TestCleanupStoragesListingFailureNamesTheBucket(t *testing.T) {
	cause := errors.New("listing failed")
	old := NOW.AddDate(0, 0, -10)
	fake := &fakeS3{listObjErrs: map[string]error{"bucket": cause}}
	storages := []*types.Storage{{CloudType: types.AWS, Name: "bucket", Region: "region", Created: old}}

	errs := cleanupStorages(testCfg(), fake.clients("region"), types.NewStorageContainer(storages), 5)

	require.Len(t, errs, 1)
	assert.EqualError(t, errs[0], "failed to clean up S3 bucket bucket in region region, its objects could not be listed: listing failed")
	assert.ErrorIs(t, errs[0], cause)
}
