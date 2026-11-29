package aws

import (
	"sort"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/ec2"
	elb "github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
)

const cloudbreakResourceTag = "Cloudera-Resource-Name"

func isMissingOrphanResource(err error) bool {
	if e, ok := err.(awserr.Error); ok {
		return e.Code() == "LoadBalancerNotFound" || e.Code() == "TargetGroupNotFound"
	}
	return false
}

// An active LB is not necessarily in use. Only tagged, consistently owned NLBs
// with no compute, CF ownership, registered targets or endpoint service qualify.
// No EIPs, security groups or target groups are attached to this synthetic stack.
func assembleOrphanLoadBalancerStack(cfg *config.Config, group string, lbs []*elb.LoadBalancer, tagsByARN map[string]types.Tags, instances []*ec2.Instance, inventory *orphanLBInventory) (*AwsNativeStack, error) {
	if group == "" || len(lbs) == 0 {
		return nil, nil
	}
	region := inventory.region
	for _, s := range inventory.stacks {
		if (s.Region == region || s.Region == "") && s.Tags[cfg.ResourceGroupingLabel] == group {
			return nil, nil
		}
	}
	stack := &AwsNativeStack{Type: TYPE_NATIVE, ID: group, Region: region, State: types.Unused, Tags: types.Tags{}}
	firstTags := tagsByARN[aws.StringValue(lbs[0].LoadBalancerArn)]
	stack.Owner = firstTags[cfg.OwnerLabel]
	if stack.Owner == "" {
		return nil, nil
	}
	for k, v := range firstTags {
		stack.Tags[k] = v
	}
	resourceCRNs := map[string]bool{}
	for _, lb := range lbs {
		arn := aws.StringValue(lb.LoadBalancerArn)
		tags := tagsByARN[arn]
		if arn == "" || aws.StringValue(lb.Type) != elb.LoadBalancerTypeEnumNetwork || lb.CreatedTime == nil || lb.CreatedTime.IsZero() || tags[cfg.ResourceGroupingLabel] != group || tags[cfg.OwnerLabel] != stack.Owner {
			return nil, nil
		}
		if _, cfOwned := tags[CF_TAG]; cfOwned {
			return nil, nil
		}
		// Provisioning LBs may not have their instances/targets yet.
		if lb.State == nil || aws.StringValue(lb.State.Code) != elb.LoadBalancerStateEnumActive {
			return nil, nil
		}
		// Label filters match tag keys only, so equal key sets make include/exclude
		// evaluate the same on the group as on every member. Values may differ
		// (e.g. resource ID/name, creation timestamp); the first member's are kept.
		if diff := diffTagKeys(firstTags, tags, cfg.IgnoreLabel); len(diff) > 0 {
			log.Debugf("[AWS] Skipping orphan load balancer group %s in %s, members have different tag keys: %v", group, region, diff)
			return nil, nil
		}
		// Any member's ignore label protects the entire group, even if values differ.
		if v, ignored := tags[cfg.IgnoreLabel]; ignored {
			stack.Tags[cfg.IgnoreLabel] = v
		}
		if crn := tags[cloudbreakResourceTag]; crn != "" {
			resourceCRNs[crn] = true
		}
		stack.LoadBalancers = append(stack.LoadBalancers, arn)
		// Use the newest member: an old LB must not age a newly created LB into cleanup.
		if lb.CreatedTime.After(stack.Created) {
			stack.Created = *lb.CreatedTime
		}
	}
	for _, i := range instances {
		if isTerminatedInstance(i) {
			continue
		}
		tags := getEc2Tags(i.Tags)
		// Includes stopped, stopping, shutting-down and CF-managed instances.
		if tags[cfg.ResourceGroupingLabel] == group || resourceCRNs[tags[cloudbreakResourceTag]] {
			return nil, nil
		}
	}
	cfIDs, err := inventory.cloudFormation()
	if err != nil {
		return nil, err
	}
	endpointIDs, err := inventory.endpointServices()
	if err != nil {
		return nil, err
	}
	for _, lb := range lbs {
		arn := aws.StringValue(lb.LoadBalancerArn)
		if cfIDs[arn] || endpointIDs[arn] {
			return nil, nil
		}
		targetGroups, err := getTargetGroupsOfLoadBalancer(inventory.elbClient, arn, region)
		if err != nil {
			if isMissingOrphanResource(err) {
				return nil, nil
			}
			return nil, err
		}
		for _, tg := range targetGroups {
			targets, err := inventory.elbClient.DescribeTargetHealth(&elb.DescribeTargetHealthInput{TargetGroupArn: tg.TargetGroupArn})
			if err != nil {
				if isMissingOrphanResource(err) {
					return nil, nil
				}
				return nil, err
			}
			// Even unhealthy/draining targets mean the LB is still referenced.
			if len(targets.TargetHealthDescriptions) != 0 {
				return nil, nil
			}
		}
	}
	return stack, nil
}

// diffTagKeys returns the keys present in only one of a and b, ignoring ignoreKey.
func diffTagKeys(a, b types.Tags, ignoreKey string) []string {
	var diff []string
	for k := range a {
		if _, ok := b[k]; !ok && k != ignoreKey {
			diff = append(diff, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok && k != ignoreKey {
			diff = append(diff, k)
		}
	}
	sort.Strings(diff)
	return diff
}
