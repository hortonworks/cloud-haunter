package aws

import (
	"fmt"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/hortonworks/cloud-haunter/types"
)

// Immutable, lazy ownership snapshots live for one region and one operation.
// Used during selection only, never as a process-wide cache. Not safe for concurrent use.
type orphanLBInventory struct {
	region      string
	cfClient    cfClient
	ec2Client   ec2Client
	elbClient   elbClient
	stacks      []*types.Stack
	cfIDs       map[string]bool
	cfErr       error
	endpointIDs map[string]bool
	endpointErr error
}

func (i *orphanLBInventory) cloudFormation() (map[string]bool, error) {
	// A non-nil map marks the load as done; errors are cached too, not retried for later groups.
	if i.cfIDs != nil {
		return i.cfIDs, i.cfErr
	}
	i.cfIDs = map[string]bool{}
	for _, s := range i.stacks {
		if s.Region != "" && s.Region != i.region {
			continue
		}
		if s.ID == "" || i.cfClient == nil {
			i.cfErr = fmt.Errorf("unverifiable CloudFormation identity/client in %s", i.region)
			return i.cfIDs, i.cfErr
		}
		request := &cloudformation.ListStackResourcesInput{StackName: aws.String(s.ID)}
		for {
			output, err := i.cfClient.ListStackResources(request)
			if err != nil {
				i.cfErr = err
				return i.cfIDs, i.cfErr
			}
			for _, r := range output.StackResourceSummaries {
				if id := aws.StringValue(r.PhysicalResourceId); id != "" {
					i.cfIDs[id] = true
				}
			}
			if aws.StringValue(output.NextToken) == "" {
				break
			}
			request.SetNextToken(*output.NextToken)
		}
	}
	return i.cfIDs, i.cfErr
}

func (i *orphanLBInventory) endpointServices() (map[string]bool, error) {
	// A non-nil map marks the load as done; errors are cached too, not retried for later groups.
	if i.endpointIDs != nil {
		return i.endpointIDs, i.endpointErr
	}
	i.endpointIDs = map[string]bool{}
	servicesByLb, err := listEndpointServicesByLoadBalancer(i.ec2Client)
	if err != nil {
		i.endpointErr = err
		return i.endpointIDs, i.endpointErr
	}
	for arn := range servicesByLb {
		i.endpointIDs[arn] = true
	}
	return i.endpointIDs, i.endpointErr
}
