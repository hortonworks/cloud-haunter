package aws

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/cloudtrail"
	"github.com/aws/aws-sdk-go/service/cloudwatch"
	"github.com/aws/aws-sdk-go/service/ec2"
	elb "github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	"github.com/stretchr/testify/assert"
)

var (
	RESOURCE_GROUPING_TAG_VALUE = "crn"
	NOW                         = time.Now()
	OWNER                       = "user"
)

// testCfg mirrors the label constants the fixtures key their tags with, so the
// free funcs under test resolve owner/grouping tags the same way production
// does. Fields left zero (DryRun, AwsExcludedRegions) match the tests' intent.
func testCfg() *config.Config {
	return &config.Config{
		OwnerLabel:            config.DefaultOwnerLabel,
		ResourceGroupingLabel: config.DefaultResourceGroupingLabel,
	}
}

func TestProviderInit(t *testing.T) {
	provider := awsProvider{}

	provider.init(func() ([]string, error) {
		return []string{"region1", "region2"}, nil
	}, false)

	assert.Equal(t, 2, len(provider.ec2Clients))
}

func TestGetRunningInstances(t *testing.T) {
	ec2Clients := map[string]ec2Client{"region": mockEc2Client{operationChannel: make(chan string, 10)}}
	ctClients := map[string]cloudTrailClient{"region": mockCtClient{}}

	instances, _ := getInstances(testCfg(), types.AWS, ec2Clients, ctClients)

	assert.Equal(t, 1, len(instances))
}

func TestGetAccesses(t *testing.T) {
	accesses, _ := getAccesses(types.AWS, mockIamClient{})

	assert.Equal(t, 1, len(accesses))
}

func TestGetRegions(t *testing.T) {
	regions, _ := getRegions(testCfg(), mockEc2Client{operationChannel: make(chan string, 10)})

	assert.Equal(t, 1, len(regions))
}

func TestDeleteVolumes(t *testing.T) {
	region1Chan := make(chan string)
	region2Chan := make(chan string)
	clients := map[string]ec2Client{
		"region-1": mockEc2Client{deregisterVolumesChannel: region1Chan, operationChannel: make(chan string, 10)},
		"region-2": mockEc2Client{deregisterVolumesChannel: region2Chan, operationChannel: make(chan string, 10)},
	}
	volumes := []*types.Disk{
		{CloudType: types.AWS, ID: "disk-id-1", Region: "region-1"},
		{CloudType: types.AWS, ID: "disk-id-2", Region: "region-2"},
	}

	go func() {
		defer close(region1Chan)
		defer close(region2Chan)

		deleteVolumes(testCfg(), types.AWS, clients, volumes)
	}()

	assert.Equal(t, "disk-id-1", <-region1Chan)
	assert.Equal(t, "disk-id-2", <-region2Chan)
}

func TestDeleteImages(t *testing.T) {
	region1Chan := make(chan string)
	region2Chan := make(chan string)
	clients := map[string]ec2Client{
		"region-1": mockEc2Client{deregisterImagesChannel: region1Chan, operationChannel: make(chan string, 10)},
		"region-2": mockEc2Client{deregisterImagesChannel: region2Chan, operationChannel: make(chan string, 10)},
	}
	images := []*types.Image{
		{CloudType: types.AWS, ID: "ami-id-1", Region: "region-1"},
		{CloudType: types.AWS, ID: "ami-id-2", Region: "region-2"},
	}

	go func() {
		defer close(region1Chan)
		defer close(region2Chan)

		deleteImages(testCfg(), types.AWS, clients, images)
	}()

	assert.Equal(t, "ami-id-1", <-region1Chan)
	assert.Equal(t, "ami-id-2", <-region2Chan)
}

// recordOperations runs fn and returns the client calls recorded on operationChannel, in order.
// The channel is drained while fn runs, so its buffer size does not matter.
// fn must return only after every call it started has finished.
func recordOperations(operationChannel chan string, fn func()) []string {
	var operations []string
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for operation := range operationChannel {
			operations = append(operations, operation)
		}
	}()
	fn()
	close(operationChannel)
	<-drained
	return operations
}

func TestTerminateInstances(t *testing.T) {
	cases := []struct {
		name     string
		dryRun   bool
		expected []string
	}{
		{"terminates and waits", false, []string{"TerminateInstances:i-1,i-2", "WaitUntilInstanceTerminated:i-1,i-2"}},
		{"dry-run sends no request", true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operationChannel := make(chan string)
			cfg := testCfg()
			cfg.DryRun = tc.dryRun
			ec2Clients := map[string]ec2Client{"region": mockEc2Client{operationChannel: operationChannel}}
			instances := []*types.Instance{
				{CloudType: types.AWS, ID: "i-1", Region: "region"},
				{CloudType: types.AWS, ID: "i-2", Region: "region"},
			}

			var errs []error
			operations := recordOperations(operationChannel, func() {
				errs = terminateInstances(cfg, ec2Clients, instances)
			})

			assert.Empty(t, errs)
			assert.Equal(t, tc.expected, operations)
		})
	}
}

func TestStopInstances(t *testing.T) {
	describe := "DescribeAutoScalingInstances:i-asg,i-plain,i-spot"
	cases := []struct {
		name     string
		dryRun   bool
		expected []string
	}{
		{"suspends ASG, stops on-demand, terminates spot", false, []string{
			describe, "SuspendProcesses:asg-1", "StopInstances:i-asg,i-plain", "TerminateInstances:i-spot"}},
		{"dry-run only reads", true, []string{describe}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operationChannel := make(chan string)
			cfg := testCfg()
			cfg.DryRun = tc.dryRun
			ec2Clients := map[string]ec2Client{"region": mockEc2Client{operationChannel: operationChannel}}
			asgClients := map[string]autoScalingClient{"region": mockAsgClient{
				asgByInstanceID:  map[string]string{"i-asg": "asg-1"},
				operationChannel: operationChannel,
			}}
			instances := []*types.Instance{
				{CloudType: types.AWS, ID: "i-asg", Region: "region"},
				{CloudType: types.AWS, ID: "i-plain", Region: "region"},
				{CloudType: types.AWS, ID: "i-spot", Region: "region", Ephemeral: true},
			}

			var errs []error
			operations := recordOperations(operationChannel, func() {
				errs = stopInstances(cfg, ec2Clients, asgClients, instances)
			})

			assert.Empty(t, errs)
			assert.Equal(t, tc.expected, operations)
		})
	}
}

func TestStopDatabases(t *testing.T) {
	cases := []struct {
		name     string
		dryRun   bool
		expected []string
	}{
		{"stops database", false, []string{"StopDBInstance:db-1"}},
		{"dry-run sends no request", true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operationChannel := make(chan string)
			cfg := testCfg()
			cfg.DryRun = tc.dryRun
			rdsClients := map[string]rdsClient{"region": mockRdsClient{operationChannel: operationChannel}}
			databases := []*types.Database{{CloudType: types.AWS, Name: "db-1", Region: "region"}}

			var errs []error
			operations := recordOperations(operationChannel, func() {
				errs = stopDatabases(cfg, rdsClients, databases)
			})

			assert.Empty(t, errs)
			assert.Equal(t, tc.expected, operations)
		})
	}
}

func TestNewInstanceWithName(t *testing.T) {
	ec2Instance := newTestInstance()
	ec2Instance.Tags = []*ec2.Tag{{Key: &(&types.S{S: "Name"}).S, Value: &(&types.S{S: "name"}).S}}

	instance := newInstance(testCfg(), types.AWS, ec2Instance)

	assert.Equal(t, "name", instance.Name)
}

func TestNewInstanceMissingName(t *testing.T) {
	instance := newInstance(testCfg(), types.AWS, newTestInstance())

	assert.Equal(t, "ID", instance.Name)
}
func TestGetTags(t *testing.T) {
	assert.Equal(t, types.Tags{"k": "v"}, getEc2Tags([]*ec2.Tag{{Key: &(&types.S{S: "k"}).S, Value: &(&types.S{S: "v"}).S}}))
}

func TestGetRegionFromAvailabilityZoneOk(t *testing.T) {
	assert.Equal(t, "availabiltyzon", getRegionFromAvailabilityZone(&(&types.S{S: "availabiltyzone"}).S))
}

func TestGetRegionFromAvailabilityZoneNil(t *testing.T) {
	assert.Equal(t, "", getRegionFromAvailabilityZone(nil))
}

func TestGetRegionFromAvailabilityZoneLessThanOne(t *testing.T) {
	assert.Equal(t, "", getRegionFromAvailabilityZone(&(&types.S{S: "s"}).S))
}

func TestGgetNameIDPairs(t *testing.T) {
	instIDNames, instanceIDs := getNameIDPairs([]*types.Instance{{Name: "name", ID: "id"}})

	assert.Equal(t, 1, len(instIDNames))
	assert.Equal(t, 1, len(instanceIDs))
	assert.Equal(t, "name", instIDNames["id"])
	assert.Equal(t, "id", *instanceIDs[0])
}

func TestRemoveInstance(t *testing.T) {
	instanceIDs := removeInstance([]*string{&(&types.S{S: "ID1"}).S, &(&types.S{S: "ID2"}).S}, &(&types.S{S: "ID1"}).S)

	assert.Equal(t, 1, len(instanceIDs))
	assert.Equal(t, "ID2", *instanceIDs[0])
}

func TestNewStackOwner(t *testing.T) {
	ownerTag := cloudformation.Tag{}
	ownerTag.SetKey("owner")
	ownerTag.SetValue("validOwner")
	cfStack := cloudformation.Stack{}
	cfStack.SetStackId("id")
	cfStack.SetStackName("name")
	cfStack.SetTags([]*cloudformation.Tag{&ownerTag})

	stack := newStack(testCfg(), types.AWS, &cfStack, "us-west-1")

	assert.Equal(t, "validOwner", stack.Owner)
}

func TestGetVpcs(t *testing.T) {
	operationChannel := make(chan string)

	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}

	var resource *types.Resource

	go func() {
		defer close(operationChannel)

		resources, err := getVpcs(testCfg(), types.AWS, ec2Clients, "")
		assert.Nil(t, err)
		assert.Equal(t, 1, len(resources))
		resource = resources[0]
	}()

	for range operationChannel {
		// ignore
	}

	assert.Equal(t, "test-vpc-id", resource.ID)
	assert.Equal(t, "test-vpc", resource.Name)
	assert.Equal(t, types.AWS, resource.CloudType)
	assert.Equal(t, getEc2Tags(getVpcTags()), resource.Tags)
	assert.Equal(t, OWNER, resource.Owner)
	assert.Equal(t, "eu-central-1", resource.Region)
	assert.Equal(t, types.Vpc, resource.ResourceType)
}

func TestDeleteVpcs(t *testing.T) {
	operationChannel := make(chan string)

	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	vpcs := []*types.Resource{
		{
			ID:           "test-vpc-id",
			Name:         "test-vpc-name",
			Tags:         getEc2Tags(getVpcTags()),
			Owner:        OWNER,
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.Vpc,
		},
	}

	go func() {
		defer close(operationChannel)

		deleteVpcs(testCfg(), ec2Clients, vpcs, "")
	}()

	assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
	assert.Equal(t, "DeleteVpcEndpoints:vpc-endpoint-id-1,vpc-endpoint-id-2", <-operationChannel)
	assert.Equal(t, "DescribeNatGateways", <-operationChannel)
	assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
	assert.Equal(t, "DeleteNetworkInterface:eni-id-1", <-operationChannel)
	assert.Equal(t, "DescribeInternetGateways", <-operationChannel)
	assert.Equal(t, "DetachInternetGateway:igw1", <-operationChannel)
	assert.Equal(t, "DeleteInternetGateway:igw1", <-operationChannel)
	assert.Equal(t, "DescribeEgressOnlyInternetGateways", <-operationChannel)
	assert.Equal(t, "DeleteEgressOnlyInternetGateway:eigw-id-1", <-operationChannel)
	assert.Equal(t, "DescribeRouteTables", <-operationChannel)
	assert.Equal(t, "DeleteRouteTable:routeTable1", <-operationChannel)
	assert.Equal(t, "DescribeSubnets", <-operationChannel)
	assert.Equal(t, "DeleteSubnet:subnet-id-1", <-operationChannel)
	assert.Equal(t, "DeleteSubnet:subnet-id-2", <-operationChannel)
	assert.Equal(t, "DescribeNetworkAcls", <-operationChannel)
	assert.Equal(t, "DeleteNetworkAcl:networkAcl1", <-operationChannel)
	assert.Equal(t, "DescribeSecurityGroups", <-operationChannel)
	assert.Equal(t, "DeleteSecurityGroup:custom-group-id", <-operationChannel)
	assert.Equal(t, "DeleteVpc:test-vpc-id", <-operationChannel)
}

// TestDeleteVpcsWaitsForEniBackedResources covers that the VPC teardown stops after the
// asynchronous endpoint and NAT gateway deletion is started: their requester-managed network
// interfaces are still in use, detaching them is not permitted and would fail the whole run.
func TestDeleteVpcsWaitsForEniBackedResources(t *testing.T) {
	vpcs := []*types.Resource{
		{
			ID:           "test-vpc-id",
			Name:         "test-vpc-name",
			Tags:         getEc2Tags(getVpcTags()),
			Owner:        OWNER,
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.Vpc,
		},
	}

	for name, tc := range map[string]struct {
		natGateways  []*ec2.NatGateway
		vpcEndpoints []*ec2.VpcEndpoint
		deleted      bool
	}{
		"available NAT gateway is deleted": {
			natGateways:  []*ec2.NatGateway{{NatGatewayId: aws.String("ngw-id-1"), State: aws.String(ec2.NatGatewayStateAvailable)}},
			vpcEndpoints: []*ec2.VpcEndpoint{},
			deleted:      true,
		},
		"NAT gateway already being deleted still holds its interface": {
			natGateways:  []*ec2.NatGateway{{NatGatewayId: aws.String("ngw-id-1"), State: aws.String(ec2.NatGatewayStateDeleting)}},
			vpcEndpoints: []*ec2.VpcEndpoint{},
		},
		"interface endpoint without NAT gateway": {
			vpcEndpoints: []*ec2.VpcEndpoint{{VpcEndpointId: aws.String("vpce-1"), VpcEndpointType: aws.String(ec2.VpcEndpointTypeInterface)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			operationChannel := make(chan string)
			states := []string{}
			ec2Clients := map[string]ec2Client{
				"eu-central-1": mockEc2Client{
					operationChannel: operationChannel,
					natGateways:      tc.natGateways,
					vpcEndpoints:     tc.vpcEndpoints,
					natGatewayStates: &states,
				},
			}

			go func() {
				defer close(operationChannel)

				deleteVpcs(testCfg(), ec2Clients, vpcs, "")
			}()

			assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
			assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
			assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
			if len(tc.vpcEndpoints) > 0 {
				assert.Equal(t, "DeleteVpcEndpoints:vpce-1", <-operationChannel)
			}
			assert.Equal(t, "DescribeNatGateways", <-operationChannel)
			if tc.deleted {
				assert.Equal(t, "DeleteNatGateway:ngw-id-1", <-operationChannel)
			}

			operation, more := <-operationChannel
			assert.False(t, more, "the teardown continued with: %s", operation)
			// Deleted NAT gateways stay visible for about an hour, only these states matter.
			assert.Equal(t, []string{
				ec2.NatGatewayStatePending,
				ec2.NatGatewayStateAvailable,
				ec2.NatGatewayStateDeleting,
			}, states)
		})
	}
}

func testVpcResources() []*types.Resource {
	return []*types.Resource{
		{
			ID:           "test-vpc-id",
			Name:         "test-vpc-name",
			Tags:         getEc2Tags(getVpcTags()),
			Owner:        OWNER,
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.Vpc,
		},
	}
}

// TestDeleteVpcsSkipsVpcWithServiceManagedEndpoint covers that a VPC with an endpoint that only
// its service can delete is reported as a blocker, in dry-run too, and skipped with a warning
// instead of an error.
func TestDeleteVpcsSkipsVpcWithServiceManagedEndpoint(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry-run %t", dryRun), func(t *testing.T) {
			operationChannel := make(chan string)
			ec2Clients := map[string]ec2Client{
				"eu-central-1": mockEc2Client{operationChannel: operationChannel, vpcEndpoints: []*ec2.VpcEndpoint{
					{VpcEndpointId: aws.String("vpce-1"), VpcEndpointType: aws.String(ec2.VpcEndpointTypeInterface), RequesterManaged: aws.Bool(true)},
				}},
			}
			cfg := testCfg()
			cfg.DryRun = dryRun

			var errs []error
			go func() {
				defer close(operationChannel)

				errs = deleteVpcs(cfg, ec2Clients, testVpcResources(), "")
			}()

			assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
			assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
			operation, more := <-operationChannel
			assert.False(t, more, "the teardown continued with: %s", operation)
			assert.Empty(t, errs)
		})
	}
}

// TestDeleteVpcsFailsOnUnsuccessfulEndpointDeletion covers that per-endpoint failures, which
// DeleteVpcEndpoints reports without failing the call itself, are not swallowed.
func TestDeleteVpcsFailsOnUnsuccessfulEndpointDeletion(t *testing.T) {
	operationChannel := make(chan string)
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{
			operationChannel: operationChannel,
			vpcEndpoints: []*ec2.VpcEndpoint{
				{VpcEndpointId: aws.String("vpce-1"), VpcEndpointType: aws.String(ec2.VpcEndpointTypeInterface)},
			},
			unsuccessfulEndpoints: []*ec2.UnsuccessfulItem{
				{ResourceId: aws.String("vpce-1"), Error: &ec2.UnsuccessfulItemError{Message: aws.String("not permitted")}},
			},
		},
	}

	var errs []error
	go func() {
		defer close(operationChannel)

		errs = deleteVpcs(testCfg(), ec2Clients, testVpcResources(), "")
	}()

	assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
	assert.Equal(t, "DeleteVpcEndpoints:vpce-1", <-operationChannel)
	operation, more := <-operationChannel
	assert.False(t, more, "the teardown continued with: %s", operation)
	assert.Len(t, errs, 1)
}

func TestGetVpcsSkipsDefaultAndSharedVpcs(t *testing.T) {
	operationChannel := make(chan string, 10)
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel, vpcs: []*ec2.Vpc{
			{VpcId: aws.String("own-vpc"), OwnerId: aws.String("111111111111"), Tags: getVpcTags()},
			{VpcId: aws.String("default-vpc"), OwnerId: aws.String("111111111111"), IsDefault: aws.Bool(true)},
			{VpcId: aws.String("shared-vpc"), OwnerId: aws.String("222222222222")},
		}},
	}

	resources, err := getVpcs(testCfg(), types.AWS, ec2Clients, "111111111111")

	assert.Nil(t, err)
	assert.Equal(t, 1, len(resources))
	assert.Equal(t, "own-vpc", resources[0].ID)
}

func TestGetVpcsKeepsForeignVpcsWithoutAccountID(t *testing.T) {
	operationChannel := make(chan string, 10)
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel, vpcs: []*ec2.Vpc{
			{VpcId: aws.String("default-vpc"), IsDefault: aws.Bool(true)},
			{VpcId: aws.String("shared-vpc"), OwnerId: aws.String("222222222222")},
		}},
	}

	resources, err := getVpcs(testCfg(), types.AWS, ec2Clients, "")

	assert.Nil(t, err)
	assert.Equal(t, 1, len(resources))
	assert.Equal(t, "shared-vpc", resources[0].ID)
}

func TestDeleteVpcsSkipsVpcInUse(t *testing.T) {
	testCases := map[string]*ec2.NetworkInterface{
		"instance attached": {
			NetworkInterfaceId: aws.String("eni-1"),
			OwnerId:            aws.String("111111111111"),
			Attachment:         &ec2.NetworkInterfaceAttachment{AttachmentId: aws.String("eni-attach-1"), InstanceId: aws.String("i-1")},
		},
		"requester managed": {
			NetworkInterfaceId: aws.String("eni-1"),
			OwnerId:            aws.String("111111111111"),
			RequesterManaged:   aws.Bool(true),
			InterfaceType:      aws.String("network_load_balancer"),
			Description:        aws.String("ELB net/lb/1"),
		},
		"foreign owned": {
			NetworkInterfaceId: aws.String("eni-1"),
			OwnerId:            aws.String("222222222222"),
		},
	}
	for name, eni := range testCases {
		t.Run(name, func(t *testing.T) {
			operationChannel := make(chan string, 100)
			ec2Clients := map[string]ec2Client{
				"eu-central-1": mockEc2Client{operationChannel: operationChannel, networkInterfaces: []*ec2.NetworkInterface{eni}},
			}
			vpcs := []*types.Resource{{ID: "test-vpc-id", Region: "eu-central-1", ResourceType: types.Vpc, CloudType: types.AWS}}

			errs := deleteVpcs(testCfg(), ec2Clients, vpcs, "111111111111")
			close(operationChannel)

			assert.Empty(t, errs)
			var ops []string
			for op := range operationChannel {
				ops = append(ops, op)
			}
			assert.Equal(t, []string{"DescribeNetworkInterfaces", "DescribeVpcEndpoints"}, ops)
		})
	}
}

func TestFindVpcBlockers(t *testing.T) {
	operationChannel := make(chan string, 10)
	client := mockEc2Client{operationChannel: operationChannel, networkInterfaces: []*ec2.NetworkInterface{
		{NetworkInterfaceId: aws.String("eni-free"), OwnerId: aws.String("111111111111")},
		{NetworkInterfaceId: aws.String("eni-detached"), OwnerId: aws.String("111111111111"), Attachment: &ec2.NetworkInterfaceAttachment{AttachmentId: aws.String("a")}},
		{NetworkInterfaceId: aws.String("eni-inst"), OwnerId: aws.String("111111111111"), Attachment: &ec2.NetworkInterfaceAttachment{InstanceId: aws.String("i-1")}},
		{NetworkInterfaceId: aws.String("eni-rm"), OwnerId: aws.String("111111111111"), RequesterManaged: aws.Bool(true), InterfaceType: aws.String("network_load_balancer"), Description: aws.String("desc")},
		{NetworkInterfaceId: aws.String("eni-nat"), OwnerId: aws.String("111111111111"), RequesterManaged: aws.Bool(true), InterfaceType: aws.String("nat_gateway")},
		{NetworkInterfaceId: aws.String("eni-nat-enum"), OwnerId: aws.String("111111111111"), RequesterManaged: aws.Bool(true), InterfaceType: aws.String(ec2.NetworkInterfaceTypeNatGateway),
			Attachment: &ec2.NetworkInterfaceAttachment{InstanceOwnerId: aws.String("amazon-aws")}},
		{NetworkInterfaceId: aws.String("eni-vpce"), OwnerId: aws.String("111111111111"), RequesterManaged: aws.Bool(true), InterfaceType: aws.String("vpc_endpoint")},
		{NetworkInterfaceId: aws.String("eni-vpce-foreign"), OwnerId: aws.String("222222222222"), RequesterManaged: aws.Bool(true), InterfaceType: aws.String("vpc_endpoint")},
		{NetworkInterfaceId: aws.String("eni-foreign"), OwnerId: aws.String("222222222222")},
		{NetworkInterfaceId: aws.String("eni-foreign-attachment"), OwnerId: aws.String("111111111111"),
			Attachment: &ec2.NetworkInterfaceAttachment{AttachmentId: aws.String("a"), InstanceOwnerId: aws.String("333333333333")}},
	}, vpcEndpoints: []*ec2.VpcEndpoint{
		{VpcEndpointId: aws.String("vpce-own"), VpcEndpointType: aws.String(ec2.VpcEndpointTypeInterface)},
		{VpcEndpointId: aws.String("vpce-service"), VpcEndpointType: aws.String(ec2.VpcEndpointTypeInterface), RequesterManaged: aws.Bool(true)},
	}}

	blockers, err := findVpcBlockers(client, "vpc-1", "111111111111")

	assert.Nil(t, err)
	assert.Equal(t, []string{
		"network interface eni-inst is attached to instance i-1",
		"network interface eni-rm is requester-managed (type: network_load_balancer, description: desc)",
		"network interface eni-vpce-foreign is owned by account 222222222222",
		"network interface eni-foreign is owned by account 222222222222",
		"network interface eni-foreign-attachment is attached by account 333333333333",
		"endpoint vpce-service is managed by its service",
	}, blockers)

	// Without an account ID the ownership checks are disabled.
	blockers, err = findVpcBlockers(client, "vpc-1", "")
	assert.Nil(t, err)
	assert.Equal(t, 3, len(blockers))
}

// pagedEniEc2Client returns the network interfaces on two pages.
type pagedEniEc2Client struct {
	mockEc2Client
	pages *int
}

func (t pagedEniEc2Client) DescribeNetworkInterfaces(input *ec2.DescribeNetworkInterfacesInput) (*ec2.DescribeNetworkInterfacesOutput, error) {
	*t.pages++
	if aws.StringValue(input.NextToken) == "" {
		return &ec2.DescribeNetworkInterfacesOutput{
			NetworkInterfaces: []*ec2.NetworkInterface{
				{NetworkInterfaceId: aws.String("eni-page1"), Attachment: &ec2.NetworkInterfaceAttachment{InstanceId: aws.String("i-1")}},
			},
			NextToken: aws.String("page-2"),
		}, nil
	}
	return &ec2.DescribeNetworkInterfacesOutput{
		NetworkInterfaces: []*ec2.NetworkInterface{
			{NetworkInterfaceId: aws.String("eni-page2"), Attachment: &ec2.NetworkInterfaceAttachment{InstanceId: aws.String("i-2")}},
		},
		NextToken: aws.String(""),
	}, nil
}

func TestFindVpcBlockersPaginates(t *testing.T) {
	pages := 0
	client := pagedEniEc2Client{mockEc2Client: mockEc2Client{operationChannel: make(chan string, 10)}, pages: &pages}

	done := make(chan []string, 1)
	go func() {
		blockers, err := findVpcBlockers(client, "vpc-1", "")
		assert.Nil(t, err)
		done <- blockers
	}()

	select {
	case blockers := <-done:
		assert.Equal(t, 2, pages)
		assert.Equal(t, []string{
			"network interface eni-page1 is attached to instance i-1",
			"network interface eni-page2 is attached to instance i-2",
		}, blockers)
	case <-time.After(2 * time.Second):
		t.Fatal("pagination did not terminate on empty next token")
	}
}

type mockStsClient struct {
	output *sts.GetCallerIdentityOutput
	err    error
}

func (m mockStsClient) GetCallerIdentity(*sts.GetCallerIdentityInput) (*sts.GetCallerIdentityOutput, error) {
	return m.output, m.err
}

func TestFetchAccountID(t *testing.T) {
	assert.Equal(t, "111111111111", fetchAccountID("[AWS]", mockStsClient{output: &sts.GetCallerIdentityOutput{Account: aws.String("111111111111")}}))
	assert.Equal(t, "", fetchAccountID("[AWS]", mockStsClient{err: errors.New("no network")}))
}

func TestGetLoadBalancers(t *testing.T) {
	operationChannel := make(chan string)

	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}

	var resource *types.Resource

	go func() {
		defer close(operationChannel)

		resources, err := getLoadBalancers(testCfg(), types.AWS, elbClients)
		assert.Nil(t, err)
		assert.Equal(t, 1, len(resources))
		resource = resources[0]
	}()

	for range operationChannel {
		// ignore
	}

	assert.Equal(t, "lb-1", resource.ID)
	assert.Equal(t, "lb-1-name", resource.Name)
	assert.Equal(t, NOW, resource.Created)
	assert.Equal(t, types.AWS, resource.CloudType)
	assert.Equal(t, getElbTags(getResourceGroupedElbTags()), resource.Tags)
	assert.Equal(t, OWNER, resource.Owner)
	assert.Equal(t, "eu-central-1", resource.Region)
	assert.Equal(t, types.LoadBalancer, resource.ResourceType)
}

func TestDeleteLoadBalancers(t *testing.T) {
	operationChannel := make(chan string)

	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	lbs := []*types.Resource{
		{
			ID:           "lb-1",
			Name:         "lb-1-name",
			Created:      NOW,
			Tags:         getElbTags(getResourceGroupedElbTags()),
			Owner:        OWNER,
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.LoadBalancer,
		},
	}

	go func() {
		defer close(operationChannel)

		deleteLoadBalancers(testCfg(), elbClients, ec2Clients, lbs)
	}()

	assert.Equal(t, "ModifyLoadBalancerAttributes:lb-1", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpointServiceConfigurations", <-operationChannel)
	assert.Equal(t, "DeleteVpcEndpointServiceConfigurations:service-id-1", <-operationChannel)
	assert.Equal(t, "DescribeTargetGroups:lb-1", <-operationChannel)
	assert.Equal(t, "DeleteLoadBalancer:lb-1", <-operationChannel)
	assert.Equal(t, "DeleteTargetGroup:tg-1", <-operationChannel)
	_, open := <-operationChannel
	assert.False(t, open)
}

type sharedTargetGroupElbClient struct {
	mockElbClient
}

func (t sharedTargetGroupElbClient) DescribeTargetGroups(input *elb.DescribeTargetGroupsInput) (*elb.DescribeTargetGroupsOutput, error) {
	t.operationChannel <- "DescribeTargetGroups:" + *input.LoadBalancerArn
	return &elb.DescribeTargetGroupsOutput{
		TargetGroups: []*elb.TargetGroup{
			{
				TargetGroupArn:   aws.String("tg-1"),
				LoadBalancerArns: []*string{input.LoadBalancerArn, aws.String("lb-surviving")},
			},
		},
	}, nil
}

func TestDeleteLoadBalancersSkipsSharedTargetGroup(t *testing.T) {
	operationChannel := make(chan string)

	elbClients := map[string]elbClient{
		"eu-central-1": sharedTargetGroupElbClient{mockElbClient{operationChannel: operationChannel}},
	}
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	lbs := []*types.Resource{
		{
			ID:           "lb-1",
			Name:         "lb-1-name",
			Created:      NOW,
			Owner:        OWNER,
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.LoadBalancer,
		},
	}

	go func() {
		defer close(operationChannel)

		deleteLoadBalancers(testCfg(), elbClients, ec2Clients, lbs)
	}()

	assert.Equal(t, "ModifyLoadBalancerAttributes:lb-1", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpointServiceConfigurations", <-operationChannel)
	assert.Equal(t, "DeleteVpcEndpointServiceConfigurations:service-id-1", <-operationChannel)
	assert.Equal(t, "DescribeTargetGroups:lb-1", <-operationChannel)
	assert.Equal(t, "DeleteLoadBalancer:lb-1", <-operationChannel)
	_, open := <-operationChannel
	assert.False(t, open, "shared target group must not be deleted")
}

type failingEndpointServiceEc2Client struct {
	mockEc2Client
}

func (t failingEndpointServiceEc2Client) DescribeVpcEndpointServiceConfigurations(input *ec2.DescribeVpcEndpointServiceConfigurationsInput) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	t.operationChannel <- "DescribeVpcEndpointServiceConfigurations"
	return nil, errors.New("describe endpoint services failed")
}

func TestDeleteLoadBalancersEndpointServiceDescribeError(t *testing.T) {
	operationChannel := make(chan string)

	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}
	ec2Clients := map[string]ec2Client{
		"eu-central-1": failingEndpointServiceEc2Client{mockEc2Client{operationChannel: operationChannel}},
	}
	lbs := []*types.Resource{
		{
			ID:           "lb-1",
			Name:         "lb-1-name",
			CloudType:    types.AWS,
			Region:       "eu-central-1",
			ResourceType: types.LoadBalancer,
		},
	}

	var errs []error
	go func() {
		defer close(operationChannel)

		errs = deleteLoadBalancers(testCfg(), elbClients, ec2Clients, lbs)
	}()

	assert.Equal(t, "ModifyLoadBalancerAttributes:lb-1", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpointServiceConfigurations", <-operationChannel)
	assert.Equal(t, "DescribeTargetGroups:lb-1", <-operationChannel)
	assert.Equal(t, "DeleteLoadBalancer:lb-1", <-operationChannel)
	assert.Equal(t, "DeleteTargetGroup:tg-1", <-operationChannel)
	_, open := <-operationChannel
	assert.False(t, open)
	assert.Len(t, errs, 1)
}

func TestRemoveCfStack(t *testing.T) {
	operationChannel := make(chan string)

	cfClients := map[string]cfClient{
		"eu-central-1": mockCfClient{operationChannel: operationChannel},
	}
	rdsClients := map[string]rdsClient{
		"eu-central-1": mockRdsClient{operationChannel: operationChannel},
	}
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}
	cwClients := map[string]cloudWatchClient{
		"eu-central-1": mockCwClient{operationChannel: operationChannel},
	}
	stacks := []*types.Stack{
		{
			CloudType: types.AWS,
			Name:      "stack",
			Region:    "eu-central-1",
			Metadata: map[string]string{
				"type": TYPE_CF,
			},
		},
	}

	go func() {
		defer close(operationChannel)

		deleteStacks(testCfg(), cfClients, rdsClients, ec2Clients, elbClients, cwClients, stacks)
	}()

	assert.Equal(t, "DescribeStackResources", <-operationChannel)
	assert.Equal(t, "ModifyDBInstance", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpoints", <-operationChannel)
	assert.Equal(t, "DeleteVpcEndpoints:vpc-endpoint-id-1,vpc-endpoint-id-2", <-operationChannel)
	assert.Equal(t, "DescribeNatGateways", <-operationChannel)
	assert.Equal(t, "DescribeNetworkInterfaces", <-operationChannel)
	assert.Equal(t, "DeleteNetworkInterface:eni-id-1", <-operationChannel)
	assert.Equal(t, "DescribeInternetGateways", <-operationChannel)
	assert.Equal(t, "DetachInternetGateway:igw1", <-operationChannel)
	assert.Equal(t, "DeleteInternetGateway:igw1", <-operationChannel)
	assert.Equal(t, "DescribeEgressOnlyInternetGateways", <-operationChannel)
	assert.Equal(t, "DeleteEgressOnlyInternetGateway:eigw-id-1", <-operationChannel)
	assert.Equal(t, "DescribeRouteTables", <-operationChannel)
	assert.Equal(t, "DeleteRouteTable:routeTable1", <-operationChannel)
	assert.Equal(t, "DescribeSubnets", <-operationChannel)
	assert.Equal(t, "DeleteSubnet:subnet-id-1", <-operationChannel)
	assert.Equal(t, "DeleteSubnet:subnet-id-2", <-operationChannel)
	assert.Equal(t, "DescribeNetworkAcls", <-operationChannel)
	assert.Equal(t, "DeleteNetworkAcl:networkAcl1", <-operationChannel)
	assert.Equal(t, "DescribeSecurityGroups", <-operationChannel)
	assert.Equal(t, "DeleteSecurityGroup:custom-group-id", <-operationChannel)
	assert.Equal(t, "DeleteVpc:vpc-id", <-operationChannel)
	assert.Equal(t, "ModifyLoadBalancerAttributes:elb-arn", <-operationChannel)
	assert.Equal(t, "DescribeVpcEndpointServiceConfigurations", <-operationChannel)
	assert.Equal(t, "DescribeTargetGroups:elb-arn", <-operationChannel)
	assert.Equal(t, "DeleteLoadBalancer:elb-arn", <-operationChannel)
	assert.Equal(t, "DeleteTargetGroup:tg-1", <-operationChannel)
	assert.Equal(t, "DeleteStack", <-operationChannel)
	assert.Equal(t, "WaitUntilStackDeleteComplete", <-operationChannel)
}

// failingWaitCfClient is a CloudFormation stack without resources whose deletion never completes.
type failingWaitCfClient struct {
	mockCfClient
	waitErr        error
	describeOutput *cloudformation.DescribeStacksOutput
	describeErr    error
}

func (t failingWaitCfClient) DescribeStackResources(*cloudformation.DescribeStackResourcesInput) (*cloudformation.DescribeStackResourcesOutput, error) {
	t.operationChannel <- "DescribeStackResources"
	return &cloudformation.DescribeStackResourcesOutput{}, nil
}

func (t failingWaitCfClient) WaitUntilStackDeleteComplete(*cloudformation.DescribeStacksInput) error {
	t.operationChannel <- "WaitUntilStackDeleteComplete"
	return t.waitErr
}

func (t failingWaitCfClient) DescribeStacks(*cloudformation.DescribeStacksInput) (*cloudformation.DescribeStacksOutput, error) {
	t.operationChannel <- "DescribeStacks"
	return t.describeOutput, t.describeErr
}

// TestDeleteCfStackWaiterFailure verifies that a failed wait for the stack deletion is returned without a panic,
// also when the stack has no status reason or can't be described.
func TestDeleteCfStackWaiterFailure(t *testing.T) {
	waitErr := errors.New("waiter failed")
	cases := []struct {
		name           string
		describeOutput *cloudformation.DescribeStacksOutput
		describeErr    error
		expectedErr    string
	}{
		{
			name: "stack without status reason",
			describeOutput: &cloudformation.DescribeStacksOutput{Stacks: []*cloudformation.Stack{
				{StackName: aws.String("stack"), StackStatus: aws.String(cloudformation.StackStatusDeleteFailed)},
			}},
			expectedErr: "[AWS] Cloudformation stack: stack, region: eu-central-1, is in status DELETE_FAILED with reason: ",
		},
		{
			name: "stack with status reason",
			describeOutput: &cloudformation.DescribeStacksOutput{Stacks: []*cloudformation.Stack{
				{StackName: aws.String("stack"), StackStatus: aws.String(cloudformation.StackStatusDeleteFailed), StackStatusReason: aws.String("vpc in use")},
			}},
			expectedErr: "[AWS] Cloudformation stack: stack, region: eu-central-1, is in status DELETE_FAILED with reason: vpc in use",
		},
		{name: "no stack is described", describeOutput: &cloudformation.DescribeStacksOutput{Stacks: []*cloudformation.Stack{}}, expectedErr: waitErr.Error()},
		{name: "describe returns no output", expectedErr: waitErr.Error()},
		{name: "describe fails", describeErr: errors.New("describe failed"), expectedErr: waitErr.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operationChannel := make(chan string, 16)
			cf := failingWaitCfClient{
				mockCfClient:   mockCfClient{operationChannel: operationChannel},
				waitErr:        waitErr,
				describeOutput: tc.describeOutput,
				describeErr:    tc.describeErr,
			}
			stack := &types.Stack{CloudType: types.AWS, Name: "stack", Region: "eu-central-1", Metadata: map[string]string{METADATA_TYPE: TYPE_CF}}

			err := deleteCfStack(cf, mockRdsClient{operationChannel: operationChannel}, mockEc2Client{operationChannel: operationChannel},
				mockElbClient{operationChannel: operationChannel}, "eu-central-1", stack)

			assert.EqualError(t, err, tc.expectedErr)
			assert.Equal(t, []string{"DescribeStackResources", "DeleteStack", "WaitUntilStackDeleteComplete", "DescribeStacks"},
				closeAndCollectOperations(operationChannel))
		})
	}
}

// failingDeleteVpcEc2Client is an EC2 client whose VPC deletion fails with deleteVpcErr.
type failingDeleteVpcEc2Client struct {
	mockEc2Client
	deleteVpcErr error
}

func (t failingDeleteVpcEc2Client) DeleteVpc(input *ec2.DeleteVpcInput) (*ec2.DeleteVpcOutput, error) {
	t.operationChannel <- "DeleteVpc:" + *input.VpcId
	return nil, t.deleteVpcErr
}

// TestDeleteVpcWithDependenciesDeleteVpcFailure verifies that a failed VPC deletion is returned without a panic,
// also when the error is not an AWS error, and that an already deleted VPC is not a failure.
func TestDeleteVpcWithDependenciesDeleteVpcFailure(t *testing.T) {
	cases := []struct {
		name         string
		deleteVpcErr error
		expectedErr  bool
	}{
		{name: "non-AWS error", deleteVpcErr: errors.New("connection reset"), expectedErr: true},
		{name: "AWS error", deleteVpcErr: awserr.New("DependencyViolation", "vpc has dependencies", nil), expectedErr: true},
		{name: "VPC not found", deleteVpcErr: awserr.New("InvalidVpcID.NotFound", "vpc not found", nil)},
		{name: "success"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operationChannel := make(chan string, 64)
			ec2Client := failingDeleteVpcEc2Client{mockEc2Client: mockEc2Client{operationChannel: operationChannel}, deleteVpcErr: tc.deleteVpcErr}

			err := deleteVpcWithDependencies(ec2Client, "stack", "vpc-id", "eu-central-1")

			if tc.expectedErr {
				assert.Equal(t, tc.deleteVpcErr, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Contains(t, closeAndCollectOperations(operationChannel), "DeleteVpc:vpc-id")
		})
	}
}

func TestRemoveNativeStack(t *testing.T) {
	operationChannel := make(chan string)

	cfClients := map[string]cfClient{
		"eu-central-1": mockCfClient{operationChannel: operationChannel},
	}
	rdsClients := map[string]rdsClient{
		"eu-central-1": mockRdsClient{operationChannel: operationChannel},
	}
	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}
	cwClients := map[string]cloudWatchClient{
		"eu-central-1": mockCwClient{operationChannel: operationChannel},
	}
	stacks := []*types.Stack{
		{
			CloudType: types.AWS,
			Name:      "stack",
			Region:    "eu-central-1",
			Metadata: map[string]string{
				METADATA_TYPE:            TYPE_NATIVE,
				METADATA_LOAD_BALANCERS:  "lb-1,lb-2",
				METADATA_INSTANCES:       "i",
				METADATA_VOLUMES:         "vol",
				METADATA_SECURITY_GROUPS: "sg",
				METADATA_ELASTIC_IPS:     "ip",
				METADATA_ALARMS:          "alarm",
			},
		},
	}

	go func() {
		defer close(operationChannel)

		deleteStacks(testCfg(), cfClients, rdsClients, ec2Clients, elbClients, cwClients, stacks)
	}()

	assert.Equal(t, "TerminateInstances:i", <-operationChannel)
	assert.Equal(t, "WaitUntilInstanceTerminated:i", <-operationChannel)

	asyncOperations := []string{}
	for op := range operationChannel {
		asyncOperations = append(asyncOperations, op)
	}

	assert.Equal(t, 13, len(asyncOperations))
	assert.Contains(t, asyncOperations, "DeleteVolume:vol")
	assert.Contains(t, asyncOperations, "DeleteSecurityGroup:sg")
	assert.Contains(t, asyncOperations, "ModifyLoadBalancerAttributes:lb-1")
	assert.Contains(t, asyncOperations, "DeleteLoadBalancer:lb-1")
	assert.Contains(t, asyncOperations, "ModifyLoadBalancerAttributes:lb-2")
	assert.Contains(t, asyncOperations, "DeleteLoadBalancer:lb-2")
	assert.Contains(t, asyncOperations, "DescribeTargetGroups:lb-1")
	assert.Contains(t, asyncOperations, "DescribeTargetGroups:lb-2")
	assert.Contains(t, asyncOperations, "DeleteTargetGroup:tg-1")
	assert.Contains(t, asyncOperations, "DescribeVpcEndpointServiceConfigurations")
	assert.Contains(t, asyncOperations, "DeleteVpcEndpointServiceConfigurations:service-id-1")
	assert.Contains(t, asyncOperations, "ReleaseAddress:ip")
	assert.Contains(t, asyncOperations, "DeleteAlarms:alarm")
}

func TestGetNativeStacks(t *testing.T) {
	operationChannel := make(chan string)

	ec2Clients := map[string]ec2Client{
		"eu-central-1": mockEc2Client{operationChannel: operationChannel},
	}
	elbClients := map[string]elbClient{
		"eu-central-1": mockElbClient{operationChannel: operationChannel},
	}
	cwClients := map[string]cloudWatchClient{
		"eu-central-1": mockCwClient{operationChannel: operationChannel},
	}

	var stack *types.Stack

	go func() {
		defer close(operationChannel)

		stacks, err := getNativeStacks(testCfg(), types.AWS, ec2Clients, elbClients, cwClients, []*types.Stack{}, nil, nil)
		assert.Nil(t, err)
		assert.Equal(t, 1, len(stacks))
		stack = stacks[0]
	}()

	for range operationChannel {
		// ignore
	}

	assert.Equal(t, RESOURCE_GROUPING_TAG_VALUE, stack.ID)
	assert.Equal(t, RESOURCE_GROUPING_TAG_VALUE, stack.Name)
	assert.Equal(t, NOW, stack.Created)
	assert.Equal(t, types.AWS, stack.CloudType)
	assert.Equal(t, getEc2Tags(getResourceGroupedEc2Tags()), stack.Tags)
	assert.Equal(t, OWNER, stack.Owner)
	assert.Equal(t, "eu-central-1", stack.Region)
	assert.Equal(t, types.Running, stack.State)
	assert.Equal(t, TYPE_NATIVE, stack.Metadata[METADATA_TYPE])
	assert.Equal(t, "lb-1", stack.Metadata[METADATA_LOAD_BALANCERS])
	assert.Equal(t, "ID", stack.Metadata[METADATA_INSTANCES])
	assert.Equal(t, "vol-2", stack.Metadata[METADATA_VOLUMES])
	assert.Equal(t, "default-group-id,custom-group-id", stack.Metadata[METADATA_SECURITY_GROUPS])
	assert.Equal(t, "ip-1", stack.Metadata[METADATA_ELASTIC_IPS])
}

type mockEc2Client struct {
	deregisterVolumesChannel chan (string)
	deregisterImagesChannel  chan (string)
	operationChannel         chan (string)
	// vpcs, networkInterfaces, vpcEndpoints and natGateways override the default
	// DescribeVpcs/DescribeNetworkInterfaces/DescribeVpcEndpoints/DescribeNatGateways
	// responses when set.
	vpcs              []*ec2.Vpc
	networkInterfaces []*ec2.NetworkInterface
	vpcEndpoints      []*ec2.VpcEndpoint
	natGateways       []*ec2.NatGateway
	// natGatewayStates records the states the last DescribeNatGateways call filtered for.
	natGatewayStates *[]string
	// unsuccessfulEndpoints is returned by DeleteVpcEndpoints.
	unsuccessfulEndpoints []*ec2.UnsuccessfulItem
}

func (t mockEc2Client) DescribeInstances(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error) {
	t.operationChannel <- "DescribeInstances"
	return &ec2.DescribeInstancesOutput{
		Reservations: []*ec2.Reservation{
			{
				Instances: []*ec2.Instance{
					newTestInstance(),
				},
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeRegions(*ec2.DescribeRegionsInput) (*ec2.DescribeRegionsOutput, error) {
	t.operationChannel <- "DescribeRegions"
	return &ec2.DescribeRegionsOutput{
		Regions: []*ec2.Region{
			{
				RegionName: &(&types.S{S: "region"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeVolumes(input *ec2.DescribeVolumesInput) (*ec2.DescribeVolumesOutput, error) {
	t.operationChannel <- "DescribeVolumes"
	return nil, nil
}

func (t mockEc2Client) DescribeImages(input *ec2.DescribeImagesInput) (*ec2.DescribeImagesOutput, error) {
	t.operationChannel <- "DescribeImages"
	return nil, nil
}

func (t mockEc2Client) DeleteVolume(input *ec2.DeleteVolumeInput) (*ec2.DeleteVolumeOutput, error) {
	t.operationChannel <- "DeleteVolume:" + *input.VolumeId
	if t.deregisterVolumesChannel != nil {
		t.deregisterVolumesChannel <- *input.VolumeId
	}
	return nil, nil
}

func (t mockEc2Client) DetachInternetGateway(input *ec2.DetachInternetGatewayInput) (*ec2.DetachInternetGatewayOutput, error) {
	t.operationChannel <- "DetachInternetGateway:" + *input.InternetGatewayId
	return nil, nil
}

func (t mockEc2Client) DetachNetworkInterface(input *ec2.DetachNetworkInterfaceInput) (*ec2.DetachNetworkInterfaceOutput, error) {
	t.operationChannel <- "DetachNetworkInterface:" + *input.AttachmentId
	return nil, nil
}

func (t mockEc2Client) RevokeSecurityGroupEgress(input *ec2.RevokeSecurityGroupEgressInput) (*ec2.RevokeSecurityGroupEgressOutput, error) {
	t.operationChannel <- "RevokeSecurityGroupEgress:" + *input.GroupId
	return nil, nil
}

func (t mockEc2Client) RevokeSecurityGroupIngress(input *ec2.RevokeSecurityGroupIngressInput) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	t.operationChannel <- "RevokeSecurityGroupIngress:" + *input.GroupId
	return nil, nil
}

func (t mockEc2Client) DetachVolume(input *ec2.DetachVolumeInput) (*ec2.VolumeAttachment, error) {
	t.operationChannel <- "DetachVolume"
	return nil, nil
}

func (t mockEc2Client) DescribeVpcs(input *ec2.DescribeVpcsInput) (*ec2.DescribeVpcsOutput, error) {
	t.operationChannel <- "DescribeVpcs"
	if t.vpcs != nil {
		return &ec2.DescribeVpcsOutput{Vpcs: t.vpcs}, nil
	}
	return &ec2.DescribeVpcsOutput{
		Vpcs: []*ec2.Vpc{
			{
				VpcId: aws.String("test-vpc-id"),
				Tags:  getVpcTags(),
			},
		},
	}, nil
}

func (t mockEc2Client) DeregisterImage(input *ec2.DeregisterImageInput) (*ec2.DeregisterImageOutput, error) {
	t.operationChannel <- "DeregisterImage"
	t.deregisterImagesChannel <- *input.ImageId
	return nil, nil
}

func (t mockEc2Client) DescribeInternetGateways(input *ec2.DescribeInternetGatewaysInput) (*ec2.DescribeInternetGatewaysOutput, error) {
	t.operationChannel <- "DescribeInternetGateways"
	return &ec2.DescribeInternetGatewaysOutput{
		InternetGateways: []*ec2.InternetGateway{
			{
				InternetGatewayId: &(&types.S{S: "igw1"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeNetworkAcls(input *ec2.DescribeNetworkAclsInput) (*ec2.DescribeNetworkAclsOutput, error) {
	t.operationChannel <- "DescribeNetworkAcls"
	return &ec2.DescribeNetworkAclsOutput{
		NetworkAcls: []*ec2.NetworkAcl{
			{
				NetworkAclId: &(&types.S{S: "networkAcl1"}).S,
				IsDefault:    aws.Bool(false),
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeRouteTables(input *ec2.DescribeRouteTablesInput) (*ec2.DescribeRouteTablesOutput, error) {
	t.operationChannel <- "DescribeRouteTables"
	return &ec2.DescribeRouteTablesOutput{
		RouteTables: []*ec2.RouteTable{
			{
				RouteTableId: &(&types.S{S: "routeTable1"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeVpcEndpoints(input *ec2.DescribeVpcEndpointsInput) (*ec2.DescribeVpcEndpointsOutput, error) {
	t.operationChannel <- "DescribeVpcEndpoints"
	if t.vpcEndpoints != nil {
		return &ec2.DescribeVpcEndpointsOutput{VpcEndpoints: t.vpcEndpoints}, nil
	}
	return &ec2.DescribeVpcEndpointsOutput{
		VpcEndpoints: []*ec2.VpcEndpoint{
			{
				VpcEndpointId:   &(&types.S{S: "vpc-endpoint-id-1"}).S,
				VpcEndpointType: aws.String(ec2.VpcEndpointTypeGateway),
			},
			{
				VpcEndpointId:   &(&types.S{S: "vpc-endpoint-id-2"}).S,
				VpcEndpointType: aws.String(ec2.VpcEndpointTypeGateway),
			},
		},
	}, nil
}

func (t mockEc2Client) DeleteVpcEndpoints(input *ec2.DeleteVpcEndpointsInput) (*ec2.DeleteVpcEndpointsOutput, error) {
	ids := []string{}
	for _, id := range input.VpcEndpointIds {
		ids = append(ids, *id)
	}
	t.operationChannel <- "DeleteVpcEndpoints:" + strings.Join(ids, ",")
	return &ec2.DeleteVpcEndpointsOutput{Unsuccessful: t.unsuccessfulEndpoints}, nil
}

func (t mockEc2Client) DeleteVpc(input *ec2.DeleteVpcInput) (*ec2.DeleteVpcOutput, error) {
	t.operationChannel <- "DeleteVpc:" + *input.VpcId
	return nil, nil
}

func (t mockEc2Client) DeleteInternetGateway(input *ec2.DeleteInternetGatewayInput) (*ec2.DeleteInternetGatewayOutput, error) {
	t.operationChannel <- "DeleteInternetGateway:" + *input.InternetGatewayId
	return nil, nil
}

func (t mockEc2Client) DeleteEgressOnlyInternetGateway(input *ec2.DeleteEgressOnlyInternetGatewayInput) (*ec2.DeleteEgressOnlyInternetGatewayOutput, error) {
	t.operationChannel <- "DeleteEgressOnlyInternetGateway:" + *input.EgressOnlyInternetGatewayId
	return nil, nil
}

func (t mockEc2Client) DeleteNatGateway(input *ec2.DeleteNatGatewayInput) (*ec2.DeleteNatGatewayOutput, error) {
	t.operationChannel <- "DeleteNatGateway:" + *input.NatGatewayId
	return nil, nil
}

func (t mockEc2Client) DeleteNetworkInterface(input *ec2.DeleteNetworkInterfaceInput) (*ec2.DeleteNetworkInterfaceOutput, error) {
	t.operationChannel <- "DeleteNetworkInterface:" + *input.NetworkInterfaceId
	return nil, nil
}

func (t mockEc2Client) DeleteVpcEndpointServiceConfigurations(input *ec2.DeleteVpcEndpointServiceConfigurationsInput) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error) {
	ids := []string{}
	for _, id := range input.ServiceIds {
		ids = append(ids, *id)
	}
	t.operationChannel <- "DeleteVpcEndpointServiceConfigurations:" + strings.Join(ids, ",")
	return nil, nil
}

func (t mockEc2Client) DeleteNetworkAcl(input *ec2.DeleteNetworkAclInput) (*ec2.DeleteNetworkAclOutput, error) {
	t.operationChannel <- "DeleteNetworkAcl:" + *input.NetworkAclId
	return nil, nil
}

func (t mockEc2Client) DeleteRouteTable(input *ec2.DeleteRouteTableInput) (*ec2.DeleteRouteTableOutput, error) {
	t.operationChannel <- "DeleteRouteTable:" + *input.RouteTableId
	return nil, nil
}

func (t mockEc2Client) DescribeSubnets(input *ec2.DescribeSubnetsInput) (*ec2.DescribeSubnetsOutput, error) {
	t.operationChannel <- "DescribeSubnets"
	return &ec2.DescribeSubnetsOutput{
		Subnets: []*ec2.Subnet{
			{
				SubnetId: &(&types.S{S: "subnet-id-1"}).S,
			},
			{
				SubnetId: &(&types.S{S: "subnet-id-2"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeEgressOnlyInternetGateways(input *ec2.DescribeEgressOnlyInternetGatewaysInput) (*ec2.DescribeEgressOnlyInternetGatewaysOutput, error) {
	t.operationChannel <- "DescribeEgressOnlyInternetGateways"
	return &ec2.DescribeEgressOnlyInternetGatewaysOutput{
		EgressOnlyInternetGateways: []*ec2.EgressOnlyInternetGateway{
			{
				EgressOnlyInternetGatewayId: &(&types.S{S: "eigw-id-1"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeNatGateways(input *ec2.DescribeNatGatewaysInput) (*ec2.DescribeNatGatewaysOutput, error) {
	if t.natGatewayStates != nil {
		states := []string{}
		for _, filter := range input.Filter {
			if aws.StringValue(filter.Name) == "state" {
				states = append(states, aws.StringValueSlice(filter.Values)...)
			}
		}
		*t.natGatewayStates = states
	}
	t.operationChannel <- "DescribeNatGateways"
	return &ec2.DescribeNatGatewaysOutput{NatGateways: t.natGateways}, nil
}

func (t mockEc2Client) DescribeNetworkInterfaces(input *ec2.DescribeNetworkInterfacesInput) (*ec2.DescribeNetworkInterfacesOutput, error) {
	t.operationChannel <- "DescribeNetworkInterfaces"
	if t.networkInterfaces != nil {
		return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: t.networkInterfaces}, nil
	}
	return &ec2.DescribeNetworkInterfacesOutput{
		NetworkInterfaces: []*ec2.NetworkInterface{
			{
				NetworkInterfaceId: &(&types.S{S: "eni-id-1"}).S,
			},
		},
	}, nil
}

func (t mockEc2Client) DescribeVpcEndpointServiceConfigurations(input *ec2.DescribeVpcEndpointServiceConfigurationsInput) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error) {
	t.operationChannel <- "DescribeVpcEndpointServiceConfigurations"
	return &ec2.DescribeVpcEndpointServiceConfigurationsOutput{
		ServiceConfigurations: []*ec2.ServiceConfiguration{
			{
				ServiceId:               &(&types.S{S: "service-id-1"}).S,
				NetworkLoadBalancerArns: []*string{&(&types.S{S: "lb-1"}).S},
			},
		},
	}, nil
}

func (t mockEc2Client) DeleteSubnet(input *ec2.DeleteSubnetInput) (*ec2.DeleteSubnetOutput, error) {
	t.operationChannel <- "DeleteSubnet:" + *input.SubnetId
	return nil, nil
}

func (t mockEc2Client) DescribeSecurityGroups(input *ec2.DescribeSecurityGroupsInput) (*ec2.DescribeSecurityGroupsOutput, error) {
	t.operationChannel <- "DescribeSecurityGroups"
	return &ec2.DescribeSecurityGroupsOutput{
		SecurityGroups: []*ec2.SecurityGroup{
			{
				GroupId:   &(&types.S{S: "default-group-id"}).S,
				GroupName: &(&types.S{S: "default"}).S,
				Tags:      getResourceGroupedEc2Tags(),
			},
			{
				GroupId:   &(&types.S{S: "custom-group-id"}).S,
				GroupName: &(&types.S{S: "custom"}).S,
				Tags:      getResourceGroupedEc2Tags(),
			},
		},
	}, nil
}

func (t mockEc2Client) DeleteSecurityGroup(input *ec2.DeleteSecurityGroupInput) (*ec2.DeleteSecurityGroupOutput, error) {
	t.operationChannel <- "DeleteSecurityGroup:" + *input.GroupId
	return nil, nil
}

func (t mockEc2Client) DisassociateRouteTable(input *ec2.DisassociateRouteTableInput) (*ec2.DisassociateRouteTableOutput, error) {
	t.operationChannel <- "DisassociateRouteTable:" + *input.AssociationId
	return nil, nil
}

func (t mockEc2Client) TerminateInstances(input *ec2.TerminateInstancesInput) (*ec2.TerminateInstancesOutput, error) {
	t.operationChannel <- "TerminateInstances:" + strings.Join(aws.StringValueSlice(input.InstanceIds), ",")
	return nil, nil
}

func (t mockEc2Client) StopInstances(input *ec2.StopInstancesInput) (*ec2.StopInstancesOutput, error) {
	t.operationChannel <- "StopInstances:" + strings.Join(aws.StringValueSlice(input.InstanceIds), ",")
	return nil, nil
}

func (t mockEc2Client) WaitUntilInstanceTerminated(input *ec2.DescribeInstancesInput) error {
	t.operationChannel <- "WaitUntilInstanceTerminated:" + strings.Join(aws.StringValueSlice(input.InstanceIds), ",")
	return nil
}

func (t mockEc2Client) DescribeAddresses(input *ec2.DescribeAddressesInput) (*ec2.DescribeAddressesOutput, error) {
	t.operationChannel <- "DescribeAddresses"
	return &ec2.DescribeAddressesOutput{
		Addresses: []*ec2.Address{
			{
				AllocationId: aws.String("ip-1"),
				Tags:         getResourceGroupedEc2Tags(),
			},
		},
	}, nil
}

func (t mockEc2Client) ReleaseAddress(input *ec2.ReleaseAddressInput) (*ec2.ReleaseAddressOutput, error) {
	t.operationChannel <- "ReleaseAddress:" + aws.StringValue(input.AllocationId)
	return nil, nil
}

type mockCtClient struct {
}

func (t mockCtClient) LookupEvents(input *cloudtrail.LookupEventsInput) (*cloudtrail.LookupEventsOutput, error) {
	return nil, nil
}

type mockIamClient struct {
}

func (t mockIamClient) ListUsers(*iam.ListUsersInput) (*iam.ListUsersOutput, error) {
	return &iam.ListUsersOutput{
		Users: []*iam.User{
			{
				UserName: &(&types.S{S: "user"}).S,
			},
		},
	}, nil
}

func (t mockIamClient) ListAccessKeys(*iam.ListAccessKeysInput) (*iam.ListAccessKeysOutput, error) {
	now := time.Now()
	return &iam.ListAccessKeysOutput{
		AccessKeyMetadata: []*iam.AccessKeyMetadata{
			{
				AccessKeyId: &(&types.S{S: "ACCESSKEY_1"}).S,
				UserName:    &(&types.S{S: "user"}).S,
				CreateDate:  &now,
				Status:      &(&types.S{S: "Active"}).S,
			},
			{
				AccessKeyId: &(&types.S{S: "ACCESSKEY_2"}).S,
				UserName:    &(&types.S{S: "user"}).S,
				CreateDate:  &now,
				Status:      &(&types.S{S: "NotActive"}).S,
			},
		},
	}, nil
}

func newTestInstance() *ec2.Instance {
	return &ec2.Instance{
		InstanceId:   &(&types.S{S: "ID"}).S,
		LaunchTime:   &NOW,
		Placement:    &ec2.Placement{},
		InstanceType: &(&types.S{S: "m5.xlarge"}).S,
		State: &ec2.InstanceState{
			Code: aws.Int64(0),
			Name: aws.String(ec2.StateAvailable),
		},
		BlockDeviceMappings: []*ec2.InstanceBlockDeviceMapping{
			{
				DeviceName: aws.String("/dev/sda"),
				Ebs: &ec2.EbsInstanceBlockDevice{
					DeleteOnTermination: aws.Bool(true),
					VolumeId:            aws.String("vol-1"),
				},
			},
			{
				DeviceName: aws.String("/dev/sdb"),
				Ebs: &ec2.EbsInstanceBlockDevice{
					DeleteOnTermination: aws.Bool(false),
					VolumeId:            aws.String("vol-2"),
				},
			},
		},
		Tags: getResourceGroupedEc2Tags(),
	}
}

type mockCfClient struct {
	operationChannel chan (string)
}

func (t mockCfClient) DescribeStacks(*cloudformation.DescribeStacksInput) (*cloudformation.DescribeStacksOutput, error) {
	t.operationChannel <- "DescribeStacks"
	return nil, nil
}

func (t mockCfClient) DeleteStack(input *cloudformation.DeleteStackInput) (*cloudformation.DeleteStackOutput, error) {
	t.operationChannel <- "DeleteStack"
	return nil, nil
}

func (t mockCfClient) DescribeStackResource(input *cloudformation.DescribeStackResourceInput) (*cloudformation.DescribeStackResourceOutput, error) {
	t.operationChannel <- "DescribeStackResource"
	return nil, nil
}

func (t mockCfClient) DescribeStackResources(input *cloudformation.DescribeStackResourcesInput) (*cloudformation.DescribeStackResourcesOutput, error) {
	t.operationChannel <- "DescribeStackResources"
	return &cloudformation.DescribeStackResourcesOutput{
		StackResources: []*cloudformation.StackResource{
			{
				ResourceType:       &(&types.S{S: "AWS::RDS::DBInstance"}).S,
				PhysicalResourceId: &(&types.S{S: "rds-id"}).S,
				LogicalResourceId:  &(&types.S{S: "rds-id"}).S,
				ResourceStatus:     &(&types.S{S: "AVAILABLE"}).S,
			},
			{
				ResourceType:       &(&types.S{S: "AWS::EC2::VPC"}).S,
				PhysicalResourceId: &(&types.S{S: "vpc-id"}).S,
				LogicalResourceId:  &(&types.S{S: "vpc-id"}).S,
				ResourceStatus:     &(&types.S{S: "AVAILABLE"}).S,
			},
			{
				ResourceType:       &(&types.S{S: "AWS::ElasticLoadBalancingV2::LoadBalancer"}).S,
				PhysicalResourceId: &(&types.S{S: "elb-arn"}).S,
				LogicalResourceId:  &(&types.S{S: "elb-id"}).S,
				ResourceStatus:     &(&types.S{S: "AVAILABLE"}).S,
			},
		},
	}, nil
}

func (t mockCfClient) ListStackResources(input *cloudformation.ListStackResourcesInput) (*cloudformation.ListStackResourcesOutput, error) {
	t.operationChannel <- "ListStackResources"
	return &cloudformation.ListStackResourcesOutput{}, nil
}

func (t mockCfClient) WaitUntilStackDeleteComplete(input *cloudformation.DescribeStacksInput) error {
	t.operationChannel <- "WaitUntilStackDeleteComplete"
	return nil
}

type mockRdsClient struct {
	operationChannel chan (string)
}

func (t mockRdsClient) DescribeDBInstances(input *rds.DescribeDBInstancesInput) (*rds.DescribeDBInstancesOutput, error) {
	t.operationChannel <- "DescribeDBInstances"
	return nil, nil
}

func (t mockRdsClient) ListTagsForResource(input *rds.ListTagsForResourceInput) (*rds.ListTagsForResourceOutput, error) {
	t.operationChannel <- "ListTagsForResource"
	return nil, nil
}

func (t mockRdsClient) ModifyDBInstance(input *rds.ModifyDBInstanceInput) (*rds.ModifyDBInstanceOutput, error) {
	t.operationChannel <- "ModifyDBInstance"
	return nil, nil
}

func (t mockRdsClient) StopDBInstance(input *rds.StopDBInstanceInput) (*rds.StopDBInstanceOutput, error) {
	t.operationChannel <- "StopDBInstance:" + aws.StringValue(input.DBInstanceIdentifier)
	return nil, nil
}

// mockAsgClient reports the instances in asgByInstanceID as members of the given auto scaling group.
type mockAsgClient struct {
	asgByInstanceID  map[string]string
	operationChannel chan (string)
}

func (t mockAsgClient) DescribeAutoScalingInstances(input *autoscaling.DescribeAutoScalingInstancesInput) (*autoscaling.DescribeAutoScalingInstancesOutput, error) {
	t.operationChannel <- "DescribeAutoScalingInstances:" + strings.Join(aws.StringValueSlice(input.InstanceIds), ",")
	var asgInstances []*autoscaling.InstanceDetails
	for _, id := range input.InstanceIds {
		if asg, ok := t.asgByInstanceID[*id]; ok {
			asgInstances = append(asgInstances, &autoscaling.InstanceDetails{InstanceId: id, AutoScalingGroupName: aws.String(asg)})
		}
	}
	return &autoscaling.DescribeAutoScalingInstancesOutput{AutoScalingInstances: asgInstances}, nil
}

func (t mockAsgClient) SuspendProcesses(input *autoscaling.ScalingProcessQuery) (*autoscaling.SuspendProcessesOutput, error) {
	t.operationChannel <- "SuspendProcesses:" + aws.StringValue(input.AutoScalingGroupName)
	return nil, nil
}

type mockElbClient struct {
	operationChannel chan (string)
}

func (t mockElbClient) DescribeLoadBalancers(input *elb.DescribeLoadBalancersInput) (*elb.DescribeLoadBalancersOutput, error) {
	t.operationChannel <- "DescribeLoadBalancers"
	return &elb.DescribeLoadBalancersOutput{
		LoadBalancers: []*elb.LoadBalancer{
			{
				LoadBalancerArn:  aws.String("lb-1"),
				LoadBalancerName: aws.String("lb-1-name"),
				CreatedTime:      &NOW,
			},
		},
	}, nil
}

func (t mockElbClient) DescribeTags(input *elb.DescribeTagsInput) (*elb.DescribeTagsOutput, error) {
	t.operationChannel <- "DescribeLoadBalancers"
	return &elb.DescribeTagsOutput{
		TagDescriptions: []*elb.TagDescription{
			{
				ResourceArn: aws.String("lb-1"),
				Tags:        getResourceGroupedElbTags(),
			},
		},
	}, nil
}

func (t mockElbClient) DescribeTargetHealth(input *elb.DescribeTargetHealthInput) (*elb.DescribeTargetHealthOutput, error) {
	t.operationChannel <- "DescribeTargetHealth"
	return &elb.DescribeTargetHealthOutput{}, nil
}

func (t mockElbClient) DeleteLoadBalancer(input *elb.DeleteLoadBalancerInput) (*elb.DeleteLoadBalancerOutput, error) {
	t.operationChannel <- "DeleteLoadBalancer:" + *input.LoadBalancerArn
	return nil, nil
}

func (t mockElbClient) ModifyLoadBalancerAttributes(input *elb.ModifyLoadBalancerAttributesInput) (*elb.ModifyLoadBalancerAttributesOutput, error) {
	t.operationChannel <- "ModifyLoadBalancerAttributes:" + *input.LoadBalancerArn
	return nil, nil
}

func (t mockElbClient) DescribeTargetGroups(input *elb.DescribeTargetGroupsInput) (*elb.DescribeTargetGroupsOutput, error) {
	t.operationChannel <- "DescribeTargetGroups:" + *input.LoadBalancerArn
	return &elb.DescribeTargetGroupsOutput{
		TargetGroups: []*elb.TargetGroup{
			{
				TargetGroupArn:   aws.String("tg-1"),
				LoadBalancerArns: []*string{input.LoadBalancerArn},
			},
		},
	}, nil
}

func (t mockElbClient) DeleteTargetGroup(input *elb.DeleteTargetGroupInput) (*elb.DeleteTargetGroupOutput, error) {
	t.operationChannel <- "DeleteTargetGroup:" + *input.TargetGroupArn
	return nil, nil
}

type mockCwClient struct {
	operationChannel chan (string)
}

func (t mockCwClient) DescribeAlarms(input *cloudwatch.DescribeAlarmsInput) (*cloudwatch.DescribeAlarmsOutput, error) {
	t.operationChannel <- "DescribeAlarms"
	return &cloudwatch.DescribeAlarmsOutput{
		MetricAlarms: []*cloudwatch.MetricAlarm{
			{
				AlarmName: aws.String("alarm-1"),
				Dimensions: []*cloudwatch.Dimension{
					{
						Name:  aws.String("InstanceId"),
						Value: aws.String("ID"),
					},
				},
			},
		},
	}, nil
}

func (t mockCwClient) DeleteAlarms(input *cloudwatch.DeleteAlarmsInput) (*cloudwatch.DeleteAlarmsOutput, error) {
	t.operationChannel <- "DeleteAlarms:" + strings.Join(aws.StringValueSlice(input.AlarmNames), ",")
	return nil, nil
}

func getResourceGroupedElbTags() []*elb.Tag {
	return []*elb.Tag{
		{
			Key:   aws.String(config.DefaultResourceGroupingLabel),
			Value: aws.String(RESOURCE_GROUPING_TAG_VALUE),
		},
		{
			Key:   aws.String(config.DefaultOwnerLabel),
			Value: aws.String(OWNER),
		},
	}
}

func getResourceGroupedEc2Tags() []*ec2.Tag {
	return []*ec2.Tag{
		{
			Key:   aws.String(config.DefaultResourceGroupingLabel),
			Value: aws.String(RESOURCE_GROUPING_TAG_VALUE),
		},
		{
			Key:   aws.String(config.DefaultOwnerLabel),
			Value: aws.String(OWNER),
		},
	}
}

func getVpcTags() []*ec2.Tag {
	return []*ec2.Tag{
		{
			Key:   aws.String(config.DefaultResourceGroupingLabel),
			Value: aws.String(RESOURCE_GROUPING_TAG_VALUE),
		},
		{
			Key:   aws.String(config.DefaultOwnerLabel),
			Value: aws.String(OWNER),
		},
		{
			Key:   aws.String("Name"),
			Value: aws.String("test-vpc"),
		},
	}
}

// emptyTokenEc2Client returns a non-nil but empty NextToken, which must be
// treated as the last page rather than re-requesting page 1 forever.
type emptyTokenEc2Client struct {
	mockEc2Client
}

func (t emptyTokenEc2Client) DescribeVpcs(input *ec2.DescribeVpcsInput) (*ec2.DescribeVpcsOutput, error) {
	out, err := t.mockEc2Client.DescribeVpcs(input)
	out.NextToken = aws.String("")
	return out, err
}

type emptyMarkerElbClient struct {
	mockElbClient
}

func (t emptyMarkerElbClient) DescribeLoadBalancers(input *elb.DescribeLoadBalancersInput) (*elb.DescribeLoadBalancersOutput, error) {
	out, err := t.mockElbClient.DescribeLoadBalancers(input)
	out.NextMarker = aws.String("")
	return out, err
}

// runWithTimeout drains operationChannel and fails the test if fn does not
// return within 2s (a pagination regression would loop forever).
func runWithTimeout(t *testing.T, operationChannel chan string, fn func() []*types.Resource) []*types.Resource {
	t.Helper()
	go func() {
		for range operationChannel {
			// ignore
		}
	}()
	done := make(chan []*types.Resource, 1)
	go func() {
		done <- fn()
	}()
	select {
	case resources := <-done:
		return resources
	case <-time.After(2 * time.Second):
		t.Fatal("pagination did not terminate on empty next token")
		return nil
	}
}

func TestGetVpcsStopsOnEmptyNextToken(t *testing.T) {
	operationChannel := make(chan string)
	ec2Clients := map[string]ec2Client{
		"eu-central-1": emptyTokenEc2Client{mockEc2Client{operationChannel: operationChannel}},
	}

	resources := runWithTimeout(t, operationChannel, func() []*types.Resource {
		resources, err := getVpcs(testCfg(), types.AWS, ec2Clients, "")
		assert.Nil(t, err)
		return resources
	})

	assert.Equal(t, 1, len(resources))
}

func TestGetLoadBalancersStopsOnEmptyNextMarker(t *testing.T) {
	operationChannel := make(chan string)
	elbClients := map[string]elbClient{
		"eu-central-1": emptyMarkerElbClient{mockElbClient{operationChannel: operationChannel}},
	}

	resources := runWithTimeout(t, operationChannel, func() []*types.Resource {
		resources, err := getLoadBalancers(testCfg(), types.AWS, elbClients)
		assert.Nil(t, err)
		return resources
	})

	assert.Equal(t, 1, len(resources))
}

func TestNewHTTPTransportResponseHeaderTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(block)
		srv.Close()
	})

	client := &http.Client{Transport: newHTTPTransport(time.Second, 200*time.Millisecond)}
	start := time.Now()
	resp, err := client.Get(srv.URL)
	elapsed := time.Since(start)
	if resp != nil {
		resp.Body.Close()
	}

	assert.Error(t, err)
	assert.True(t, elapsed < 1500*time.Millisecond, "request took %s", elapsed)
}

func TestNewHTTPTransportDialTimeout(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	client := &http.Client{Transport: newHTTPTransport(200*time.Millisecond, time.Second)}
	start := time.Now()
	resp, err := client.Get("https://10.255.255.1:443/")
	elapsed := time.Since(start)
	if resp != nil {
		resp.Body.Close()
	}

	if err == nil {
		t.Skip("non-routable address unexpectedly reachable in this environment")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Skipf("dial did not time out in this environment: %v", err)
	}
	assert.True(t, elapsed < 1500*time.Millisecond, "dial took %s", elapsed)
}

func resetUnreachableRegions(t *testing.T) {
	clear := func() {
		unreachableRegions.Range(func(k, _ interface{}) bool {
			unreachableRegions.Delete(k)
			return true
		})
	}
	clear()
	t.Cleanup(clear)
}

type fakeRoundTripper struct {
	calls int
	err   error
}

func (f *fakeRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return nil, f.err
}

func TestRegionCircuitBreakerMarksRegionOnDialError(t *testing.T) {
	resetUnreachableRegions(t)
	next := &fakeRoundTripper{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}}
	breaker := &regionCircuitBreaker{region: "me-south-1", next: next}
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)

	_, err := breaker.RoundTrip(req)
	assert.Error(t, err)
	_, marked := unreachableRegions.Load("me-south-1")
	assert.True(t, marked)

	_, err = breaker.RoundTrip(req)
	assert.True(t, errors.Is(err, errRegionUnreachable))
	assert.Equal(t, 1, next.calls)
}

func TestRegionCircuitBreakerMarksRegionOnDNSError(t *testing.T) {
	resetUnreachableRegions(t)
	next := &fakeRoundTripper{err: &url.Error{Op: "Get", URL: "http://x", Err: &net.DNSError{Err: "no such host", Name: "x"}}}
	breaker := &regionCircuitBreaker{region: "r-dns", next: next}

	_, _ = breaker.RoundTrip(httptest.NewRequest(http.MethodGet, "http://x", nil))
	_, marked := unreachableRegions.Load("r-dns")
	assert.True(t, marked)
}

func TestRegionCircuitBreakerIgnoresNonConnectionErrors(t *testing.T) {
	resetUnreachableRegions(t)
	for _, e := range []error{
		errors.New("boom"),
		errors.New("net/http: timeout awaiting response headers"),
		&net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
	} {
		next := &fakeRoundTripper{err: e}
		breaker := &regionCircuitBreaker{region: "eu-west-1", next: next}
		req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
		_, err := breaker.RoundTrip(req)
		assert.Equal(t, e, err)
		_, _ = breaker.RoundTrip(req)
		assert.Equal(t, 2, next.calls)
	}
	_, marked := unreachableRegions.Load("eu-west-1")
	assert.False(t, marked)
}

func TestRegionCircuitBreakerIgnoresCancelledContext(t *testing.T) {
	resetUnreachableRegions(t)
	next := &fakeRoundTripper{err: &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}}
	breaker := &regionCircuitBreaker{region: "eu-west-2", next: next}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = breaker.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.com", nil).WithContext(ctx))
	_, marked := unreachableRegions.Load("eu-west-2")
	assert.False(t, marked)
}

func TestRegionCircuitBreakerEmptyRegionPassThrough(t *testing.T) {
	resetUnreachableRegions(t)
	next := &fakeRoundTripper{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}}
	breaker := &regionCircuitBreaker{next: next}
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	_, _ = breaker.RoundTrip(req)
	_, _ = breaker.RoundTrip(req)
	assert.Equal(t, 2, next.calls)
}

func TestNewSessionSkipsUnreachableRegion(t *testing.T) {
	resetUnreachableRegions(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	addr := l.Addr().String()
	assert.NoError(t, l.Close())

	const region = "test-unreachable-1"
	sess, err := newSession(func(c *aws.Config) {
		c.Region = aws.String(region)
		c.Endpoint = aws.String("http://" + addr)
		c.DisableSSL = aws.Bool(true)
		c.Credentials = credentials.NewStaticCredentials("AKID", "SECRET", "")
	})
	assert.NoError(t, err)
	attempts := 0
	sess.Handlers.Send.PushFront(func(*request.Request) { attempts++ })
	client := ec2.New(sess)

	_, err = client.DescribeVpcs(&ec2.DescribeVpcsInput{})
	assert.Error(t, err)
	assert.True(t, isRegionUnreachable(err))
	_, marked := unreachableRegions.Load(region)
	assert.True(t, marked)
	assert.Equal(t, 1, attempts, "the dial failure itself must not be retried")

	start := time.Now()
	_, err = client.DescribeVpcs(&ec2.DescribeVpcsInput{})
	assert.Less(t, time.Since(start), 100*time.Millisecond)
	assert.True(t, isRegionUnreachable(err))
	assert.Equal(t, 2, attempts, "the short-circuited call must not be retried")
}

func TestIsRegionUnreachable(t *testing.T) {
	wrapped := awserr.New(request.ErrCodeRequestError, "send request failed",
		&url.Error{Op: "Post", URL: "http://x", Err: fmt.Errorf("%w: r", errRegionUnreachable)})
	assert.True(t, isRegionUnreachable(wrapped))
	assert.False(t, isRegionUnreachable(awserr.New("X", "y", errors.New("boom"))))
	assert.False(t, isRegionUnreachable(nil))
}
