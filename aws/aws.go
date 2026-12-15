package aws

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/aws/aws-sdk-go/service/cloudformation"
	elb "github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/hortonworks/cloud-haunter/utils"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/endpoints"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/cloudtrail"
	"github.com/aws/aws-sdk-go/service/cloudwatch"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
)

const (
	TYPE_NATIVE = "Native"
	TYPE_CF     = "CloudFormation"
	CF_TAG      = "aws:cloudformation:stack-id"
	MAX_RETRIES = 5

	METADATA_TYPE            = "type"
	METADATA_LOAD_BALANCERS  = "loadBalancers"
	METADATA_INSTANCES       = "instances"
	METADATA_VOLUMES         = "volumes"
	METADATA_SECURITY_GROUPS = "securityGroups"
	METADATA_ELASTIC_IPS     = "elasticIps"
	METADATA_ALARMS          = "alarms"
	DEFAULT_REGION           = "us-east-1"

	// AWS-specific tunables (never overridden at runtime).
	awsBulkOperationSize                      = 50
	awsApiOperationRateLimit                  = 1000
	awsApiOperationRateLimitIntervalInSeconds = 30

	// HTTP timeouts keep an unreachable regional endpoint from blocking the whole run.
	awsHTTPDialTimeout           = 10 * time.Second
	awsHTTPResponseHeaderTimeout = 30 * time.Second
)

var rateLimiter = rate.NewLimiter(rate.Every(time.Duration(awsApiOperationRateLimitIntervalInSeconds)*time.Second), awsApiOperationRateLimit)

type awsProvider struct {
	cfg                  *config.Config
	ec2Clients           map[string]*ec2.EC2
	autoScalingClients   map[string]*autoscaling.AutoScaling
	cloudTrailClient     map[string]*cloudtrail.CloudTrail
	cloudFormationClient map[string]*cloudformation.CloudFormation
	rdsClients           map[string]*rds.RDS
	elbClients           map[string]*elb.ELBV2
	cloudWatchClients    map[string]*cloudwatch.CloudWatch
	s3Clients            map[string]*s3.S3
	iamClient            *iam.IAM
	govCloud             bool
	// accountID is the AWS account the credentials belong to. Empty if it could not be
	// determined, in which case ownership checks are disabled.
	accountID string
}

type stsClient interface {
	GetCallerIdentity(*sts.GetCallerIdentityInput) (*sts.GetCallerIdentityOutput, error)
}

// fetchAccountID returns the account ID of the current credentials, or an empty string
// (with a warning) if it cannot be determined.
func fetchAccountID(logPrefix string, client stsClient) string {
	identity, err := client.GetCallerIdentity(&sts.GetCallerIdentityInput{})
	if err != nil {
		log.Warnf("%s Failed to fetch account ID, ownership checks are disabled, err: %s", logPrefix, err)
		return ""
	}
	accountID := aws.StringValue(identity.Account)
	log.Debugf("%s Account ID: %s", logPrefix, accountID)
	return accountID
}

type ThrottledTransport struct {
	roundTripperWrap http.RoundTripper
	ratelimiter      *rate.Limiter
}

// Register wires the AWS (and AWS GOV) providers into the cloud-provider
// registry with cfg injected. main calls it once after building the config;
// client init is deferred to first use and memoized.
func Register(cfg *config.Config) {
	if !awsCredentialsPresent("[AWS]") {
		return
	}
	p := &awsProvider{cfg: cfg}
	var once sync.Once
	cfg.CloudProviders[types.AWS] = func() types.CloudProvider {
		once.Do(func() {
			log.Debug("[AWS] Trying to prepare")
			ec2Client, err := newEc2Client("eu-west-1")
			if err != nil {
				panic("[AWS] Failed to create ec2 client, err: " + err.Error())
			}
			err = p.init(func() ([]string, error) {
				log.Debug("[AWS] Fetching regions")
				return getRegions(cfg, ec2Client)
			}, false)
			if err != nil {
				panic("[AWS] Failed to initialize provider, err: " + err.Error())
			}
			if stsClient, err := newStsClient("eu-west-1"); err != nil {
				log.Warnf("[AWS] Failed to create sts client, ownership checks are disabled, err: %s", err)
			} else {
				p.accountID = fetchAccountID("[AWS]", stsClient)
			}
			log.Info("[AWS] Successfully prepared")
		})
		return p
	}
	registerGov(cfg)
}

func awsCredentialsPresent(logPrefix string) bool {
	if len(os.Getenv("AWS_ACCESS_KEY_ID")) == 0 {
		log.Warnf("%s AWS_ACCESS_KEY_ID environment variable is missing", logPrefix)
		return false
	}
	if len(os.Getenv("AWS_SECRET_ACCESS_KEY")) == 0 {
		log.Warnf("%s AWS_SECRET_ACCESS_KEY environment variable is missing", logPrefix)
		return false
	}
	return true
}

func (p *awsProvider) init(getRegions func() ([]string, error), govCloud bool) error {
	regions, err := getRegions()
	if err != nil {
		return err
	}

	p.ec2Clients = map[string]*ec2.EC2{}
	p.s3Clients = map[string]*s3.S3{}
	p.autoScalingClients = map[string]*autoscaling.AutoScaling{}
	p.rdsClients = map[string]*rds.RDS{}
	p.elbClients = map[string]*elb.ELBV2{}
	p.cloudTrailClient = map[string]*cloudtrail.CloudTrail{}
	p.cloudFormationClient = map[string]*cloudformation.CloudFormation{}
	p.cloudWatchClients = map[string]*cloudwatch.CloudWatch{}
	p.govCloud = govCloud

	for _, region := range regions {
		if client, err := newEc2Client(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create EC2 client in region %s, err: %s", region, err.Error()))
		} else {
			p.ec2Clients[region] = client
		}

		if client, err := newS3Client(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create S3 client in region %s, err: %s", region, err.Error()))
		} else {
			p.s3Clients[region] = client
		}

		if client, err := newAutoscalingClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create ASG client in region %s, err: %s", region, err.Error()))
		} else {
			p.autoScalingClients[region] = client
		}

		if client, err := newRdsClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create RDS client in region %s, err: %s", region, err.Error()))
		} else {
			p.rdsClients[region] = client
		}

		if elbClient, err := newElbClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create ELB client in region %s, err: %s", region, err.Error()))
		} else {
			p.elbClients[region] = elbClient
		}

		if ctClient, err := newCloudTrailClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create CloudTrail client, err: %s", err.Error()))
		} else {
			p.cloudTrailClient[region] = ctClient
		}

		if cfClient, err := newCloudFormationClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create CloudFormation client, err: %s", err.Error()))
		} else {
			p.cloudFormationClient[region] = cfClient
		}

		if cwClient, err := newCloudWatchClient(region); err != nil {
			panic(fmt.Sprintf("[AWS] Failed to create CloudWatch client, err: %s", err.Error()))
		} else {
			p.cloudWatchClients[region] = cwClient
		}
	}
	if iamClient, err := newIamClient(); err != nil {
		panic(fmt.Sprintf("[AWS] Failed to create IAM client, err: %s", err.Error()))
	} else {
		p.iamClient = iamClient
	}
	return nil
}

func (p awsProvider) GetAccountName() string {
	log.Debugf("[AWS] Fetch account aliases")
	if !p.govCloud {
		if result, err := p.iamClient.ListAccountAliases(&iam.ListAccountAliasesInput{}); err != nil {
			log.Errorf("[AWS] Failed to retrieve account aliases, err: %s", err.Error())
		} else {
			var aliases []string
			for _, a := range result.AccountAliases {
				aliases = append(aliases, *a)
			}
			if len(aliases) != 0 {
				return strings.Join(aliases, ",")
			}
		}
	}
	return "unknown"
}

func (p awsProvider) GetInstances() ([]*types.Instance, error) {
	log.Debug("[AWS] Fetching instances")
	ec2Clients, ctClients := p.getEc2AndCTClientsByRegion()
	return getInstances(p.cfg, p.GetCloudType(), ec2Clients, ctClients)
}

func (p awsProvider) GetStacks() ([]*types.Stack, error) {
	log.Debug("[AWS] Fetching CloudFormation stacks")
	cfClients := p.getCFClientsByRegion()
	cfStacks, failedCFRegions, cfError := getCFStacks(p.cfg, p.GetCloudType(), cfClients)
	log.Debug("[AWS] Fetching native stacks")
	elbClients := p.getElbClientsByRegion()
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	cloudWatchClients := p.getCloudWatchClientsByRegion()
	nativeStacks, nativeError := getNativeStacks(p.cfg, p.GetCloudType(), ec2Clients, elbClients, cloudWatchClients, cfStacks, cfClients, failedCFRegions)
	return joinStacks(cfStacks, cfError, nativeStacks, nativeError)
}

// joinStacks returns the CloudFormation and native stacks with their errors. If either listing failed in every
// region, there is no partial result to keep and only that error is returned; the other listing's errors are
// already logged per region.
func joinStacks(cfStacks []*types.Stack, cfError error, nativeStacks []*types.Stack, nativeError error) ([]*types.Stack, error) {
	for _, err := range []error{cfError, nativeError} {
		if err != nil && !errors.Is(err, types.ErrPartialResult) {
			return nil, err
		}
	}
	// Partial results: stacks from healthy regions are returned along with the errors.
	return append(cfStacks, nativeStacks...), errors.Join(cfError, nativeError)
}

// regionError is the error of a region whose listing failed.
type regionError struct {
	region string
	err    error
}

// regionErrors joins the errors of the failed regions. When the other regions were still listed completely, the error
// wraps types.ErrPartialResult, so the operation keeps the items of those regions. failedRegions is the number of
// distinct failed regions, not the number of errors.
func regionErrors(errs []error, failedRegions int, allRegions int) error {
	if len(errs) == 0 {
		return nil
	}
	if failedRegions < allRegions {
		return fmt.Errorf("%w: %w", types.ErrPartialResult, errors.Join(errs...))
	}
	return errors.Join(errs...)
}

func (p awsProvider) GetResources() ([]*types.Resource, error) {
	log.Debug("[AWS] Fetching Resources")
	elbClients := p.getElbClientsByRegion()
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	vpcs, vpcsErr := getVpcs(p.cfg, p.GetCloudType(), ec2Clients, p.accountID)
	if vpcsErr != nil {
		return nil, vpcsErr
	}
	lbs, lbsErr := getLoadBalancers(p.cfg, p.GetCloudType(), elbClients)
	if lbsErr != nil {
		return nil, lbsErr
	}
	resources := append(vpcs, lbs...)
	return resources, nil
}

// getVpcs returns the VPCs of the account. Default VPCs and VPCs owned by another account
// (shared with this account via RAM) are skipped, as they cannot/must not be deleted.
func getVpcs(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client, accountID string) ([]*types.Resource, error) {
	log.Debug("[AWS] Fetching VPCs")
	vpcChan := make(chan *types.Resource)
	wg := sync.WaitGroup{}
	wg.Add(len(ec2Clients))

	for r, c := range ec2Clients {
		log.Debugf("[AWS] Fetching VPCs from region: %s", r)
		go func(region string, client ec2Client) {
			defer wg.Done()
			ec2Request := &ec2.DescribeVpcsInput{}
			for {
				vpcsOutput, vpcsErr := client.DescribeVpcs(ec2Request)
				if vpcsErr != nil {
					log.Errorf("[AWS] Failed to fetch VPCs in region %s, err: %s", region, vpcsErr)
					return
				}
				log.Debugf("[AWS] Returned number of VPCs in region %s: %d", region, len(vpcsOutput.Vpcs))
				for _, vpc := range vpcsOutput.Vpcs {
					if aws.BoolValue(vpc.IsDefault) {
						log.Debugf("[AWS] Skipping VPC: %s in region: %s, it is the default VPC", aws.StringValue(vpc.VpcId), region)
						continue
					}
					if accountID != "" && aws.StringValue(vpc.OwnerId) != accountID {
						log.Infof("[AWS] Skipping VPC: %s in region: %s, it is shared by account: %s", aws.StringValue(vpc.VpcId), region, aws.StringValue(vpc.OwnerId))
						continue
					}
					tags := make(map[string]string)
					for _, tag := range vpc.Tags {
						tags[*tag.Key] = *tag.Value
					}

					newVpc := &types.Resource{
						ID:           *vpc.VpcId,
						Name:         tags["Name"],
						CloudType:    cloudType,
						Region:       region,
						Tags:         tags,
						Owner:        tags[cfg.OwnerLabel],
						ResourceType: types.Vpc,
					}
					vpcChan <- newVpc
				}
				if token := aws.StringValue(vpcsOutput.NextToken); token != "" {
					ec2Request.SetNextToken(token)
				} else {
					break
				}
			}
		}(r, c)
	}

	go func() {
		wg.Wait()
		close(vpcChan)
	}()

	var vpcs []*types.Resource
	for vpc := range vpcChan {
		vpcs = append(vpcs, vpc)
	}

	log.Debugf("[AWS] Total number of VPCs: %d", len(vpcs))
	return vpcs, nil
}

func getLoadBalancers(cfg *config.Config, cloudType types.CloudType, elbClients map[string]elbClient) ([]*types.Resource, error) {
	log.Debug("[AWS] Fetching load balancers")
	lbChan := make(chan *types.Resource, 5)
	wg := sync.WaitGroup{}
	wg.Add(len(elbClients))

	for r, c := range elbClients {
		log.Debugf("[AWS] Fetching load balancers from region: %s", r)
		go func(region string, client elbClient) {
			defer wg.Done()
			elbRequest := &elb.DescribeLoadBalancersInput{}
			for {
				loadBalancersOutput, loadBalancersErr := client.DescribeLoadBalancers(elbRequest)
				if loadBalancersErr != nil {
					log.Errorf("[AWS] Failed to fetch load balancers in region %s, err: %s", region, loadBalancersErr)
					return
				} else {
					for _, loadBalancer := range loadBalancersOutput.LoadBalancers {
						tagsResponse, tagsErr := client.DescribeTags(&elb.DescribeTagsInput{ResourceArns: []*string{loadBalancer.LoadBalancerArn}})
						if tagsErr != nil {
							log.Errorf("[AWS] Failed to fetch tags of load balancer %s in region %s", *loadBalancer.LoadBalancerName, region)
							continue
						}
						tags := make(map[string]string)
						for _, tagDescription := range tagsResponse.TagDescriptions {
							for _, tag := range tagDescription.Tags {
								tags[*tag.Key] = *tag.Value
							}
						}
						newLoadBalancer := &types.Resource{
							ID:           *loadBalancer.LoadBalancerArn,
							Name:         *loadBalancer.LoadBalancerName,
							Created:      *loadBalancer.CreatedTime,
							CloudType:    cloudType,
							Region:       region,
							Tags:         tags,
							Owner:        tags[cfg.OwnerLabel],
							ResourceType: types.LoadBalancer,
						}
						lbChan <- newLoadBalancer
					}
				}
				if token := aws.StringValue(loadBalancersOutput.NextMarker); token != "" {
					elbRequest.SetMarker(token)
				} else {
					break
				}
			}
		}(r, c)
	}

	go func() {
		wg.Wait()
		close(lbChan)
	}()

	var loadBalancers []*types.Resource
	for lb := range lbChan {
		loadBalancers = append(loadBalancers, lb)
	}

	log.Debugf("[AWS] Total number of load balancers: %d", len(loadBalancers))
	return loadBalancers, nil
}

func (p awsProvider) GetDatabases() ([]*types.Database, error) {
	log.Debug("[AWS] Fetch databases")
	rdsClients := map[string]rdsClient{}
	ctClients := map[string]cloudTrailClient{}
	for k := range p.rdsClients {
		rdsClients[k] = p.rdsClients[k]
		ctClients[k] = p.cloudTrailClient[k]
	}
	return getDatabases(p.cfg, p.GetCloudType(), rdsClients, ctClients)
}

func (p awsProvider) DeleteDatabases(databases *types.DatabaseContainer) []error {
	log.Debug("[AWS] Deleting databases")
	regionDatabases := map[string][]*types.Database{}
	for _, database := range databases.Get(p.GetCloudType()) {
		regionDatabases[database.Region] = append(regionDatabases[database.Region], database)
	}
	log.Debugf("[AWS] Deleting databases: %v", regionDatabases)

	wg := sync.WaitGroup{}
	wg.Add(len(regionDatabases))
	errChan := make(chan error)

	for r, db := range regionDatabases {
		go func(region string, databases []*types.Database) {
			defer wg.Done()
			for _, db := range databases {
				if p.cfg.DryRun {
					log.Infof("[AWS] Dry-run set, database is not deleted: %s", db.Name)
				} else {
					log.Infof("[AWS] Delete database: %s", db.Name)
					if _, err := p.rdsClients[region].DeleteDBInstance(&rds.DeleteDBInstanceInput{
						DBInstanceIdentifier: &db.Name,
					}); err != nil {
						errChan <- logError(fmt.Errorf("failed to delete database %s in region %s: %w", db.Name, region, err))
					}
				}
			}
		}(r, db)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func (p awsProvider) GetDisks() ([]*types.Disk, error) {
	log.Debug("[AWS] Fetch volumes")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return getDisks(p.cfg, p.GetCloudType(), ec2Clients)
}

func (p awsProvider) getEc2AndCTClientsByRegion() (map[string]ec2Client, map[string]cloudTrailClient) {
	ec2Clients := map[string]ec2Client{}
	ctClients := map[string]cloudTrailClient{}
	for k := range p.ec2Clients {
		ec2Clients[k] = p.ec2Clients[k]
		ctClients[k] = p.cloudTrailClient[k]
	}
	return ec2Clients, ctClients
}

func (p awsProvider) getElbClientsByRegion() map[string]elbClient {
	elbClients := map[string]elbClient{}
	for k := range p.elbClients {
		elbClients[k] = p.elbClients[k]
	}
	return elbClients
}

func (p awsProvider) getCFClientsByRegion() map[string]cfClient {
	cfClients := map[string]cfClient{}
	for k := range p.cloudFormationClient {
		cfClients[k] = p.cloudFormationClient[k]
	}
	return cfClients
}

func (p awsProvider) getRdsClientsByRegion() map[string]rdsClient {
	rdsClients := map[string]rdsClient{}
	for k := range p.rdsClients {
		rdsClients[k] = p.rdsClients[k]
	}
	return rdsClients
}

func (p awsProvider) getAutoScalingClientsByRegion() map[string]autoScalingClient {
	asgClients := map[string]autoScalingClient{}
	for k := range p.autoScalingClients {
		asgClients[k] = p.autoScalingClients[k]
	}
	return asgClients
}

func (p awsProvider) getCloudWatchClientsByRegion() map[string]cloudWatchClient {
	cwClients := map[string]cloudWatchClient{}
	for k := range p.cloudWatchClients {
		cwClients[k] = p.cloudWatchClients[k]
	}
	return cwClients
}

func (p awsProvider) getCloudS3ClientsByRegion() map[string]s3Client {
	s3Clients := map[string]s3Client{}
	for k := range p.s3Clients {
		s3Clients[k] = p.s3Clients[k]
	}
	return s3Clients
}

func (p awsProvider) TerminateInstances(instances *types.InstanceContainer) []error {
	log.Debug("[AWS] Terminating instances")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return terminateInstances(p.cfg, ec2Clients, instances.Get(p.GetCloudType()))
}

func terminateInstances(cfg *config.Config, ec2Clients map[string]ec2Client, instances []*types.Instance) []error {
	regionInstances := map[string][]string{}
	for _, instance := range instances {
		regionInstances[instance.Region] = append(regionInstances[instance.Region], instance.ID)
	}
	log.Debugf("[AWS] Terminating instances: %v", regionInstances)

	wg := sync.WaitGroup{}
	wg.Add(len(regionInstances))
	errChan := make(chan error)

	for r, i := range regionInstances {
		go func(region string, instanceIds []string) {
			defer wg.Done()

			ec2Client := ec2Clients[region]

			for i := 0; i < len(instanceIds); i += awsBulkOperationSize {
				log.Infof("[AWS] Round %d for terminate operation in region %s", (i/awsBulkOperationSize)+1, region)
				arrayEnd := i + awsBulkOperationSize
				if awsBulkOperationSize > len(instanceIds[i:]) {
					arrayEnd = i + len(instanceIds[i:])
				}

				instanceIdsChunk := instanceIds[i:arrayEnd]

				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, instances are not terminated in region %s: %v", region, instanceIdsChunk)
					continue
				}

				_, err := ec2Client.TerminateInstances(&ec2.TerminateInstancesInput{
					InstanceIds: aws.StringSlice(instanceIdsChunk),
				})
				if err != nil {
					log.Errorf("[AWS] Failed to terminate instances: %v, err: %s", instanceIdsChunk, err)
					errChan <- fmt.Errorf("failed to terminate instances %v in region %s: %w", instanceIdsChunk, region, err)
				}

				err = ec2Client.WaitUntilInstanceTerminated(&ec2.DescribeInstancesInput{
					InstanceIds: aws.StringSlice(instanceIdsChunk),
				})
				if err != nil {
					log.Errorf("[AWS] Failed to wait for terminated instances: %v, err: %s", instanceIdsChunk, err)
					errChan <- fmt.Errorf("failed to wait for the termination of instances %v in region %s: %w", instanceIdsChunk, region, err)
				}
			}
		}(r, i)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func (p awsProvider) TerminateStacks(stacks *types.StackContainer) []error {
	log.Debug("[AWS] Delete CloudFormation stacks")
	cfClients := p.getCFClientsByRegion()
	rdsClients := p.getRdsClientsByRegion()
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	elbClients := p.getElbClientsByRegion()
	cloudWatchClients := p.getCloudWatchClientsByRegion()
	return deleteStacks(p.cfg, cfClients, rdsClients, ec2Clients, elbClients, cloudWatchClients, stacks.Get(p.GetCloudType()))
}

func (p awsProvider) TerminateResources(resources *types.ResourceContainer) []error {
	log.Debug("[AWS] Delete resources")
	elbClients := p.getElbClientsByRegion()
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	deleteLoadBalancersErr := deleteLoadBalancers(p.cfg, elbClients, ec2Clients, resources.Get(p.GetCloudType()))
	deleteVpcsErr := deleteVpcs(p.cfg, ec2Clients, resources.Get(p.GetCloudType()), p.accountID)
	return append(deleteVpcsErr, deleteLoadBalancersErr...)
}

func deleteVpcs(cfg *config.Config, ec2Clients map[string]ec2Client, resources []*types.Resource, accountID string) []error {
	regionVpcs := map[string][]*types.Resource{}
	for _, resource := range resources {
		if resource.ResourceType == types.Vpc {
			regionVpcs[resource.Region] = append(regionVpcs[resource.Region], resource)
		}
	}

	wg := sync.WaitGroup{}
	errChan := make(chan error)
	wg.Add(len(regionVpcs))

	for r, v := range regionVpcs {
		go func(region string, ec2Client ec2Client, vpcs []*types.Resource) {
			defer wg.Done()
			for _, vpc := range vpcs {
				blockers, err := findVpcBlockers(ec2Client, vpc.ID, accountID)
				if err != nil {
					log.Errorf("[AWS] Failed to check network interfaces of VPC: %s in region: %s, err: %s", vpc.ID, region, err)
					errChan <- err
					continue
				}
				if len(blockers) > 0 {
					// Not an error: the VPC is legitimately in use, it is retried on the next run.
					log.Warnf("[AWS] Skipping VPC: %s in region: %s, it is still in use: %s", vpc.ID, region, strings.Join(blockers, "; "))
					continue
				}
				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, VPC not deleted: %s in region: %s", vpc.ID, region)
				} else {
					err := deleteVpcWithDependencies(ec2Client, "N/A", vpc.ID, region)
					if err != nil {
						errChan <- err
					}
				}
			}
		}(r, ec2Clients[r], v)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func deleteLoadBalancers(cfg *config.Config, elbClients map[string]elbClient, ec2Clients map[string]ec2Client, resources []*types.Resource) []error {
	regionLoadBalancers := map[string][]*types.Resource{}
	for _, resource := range resources {
		if resource.ResourceType == types.LoadBalancer {
			regionLoadBalancers[resource.Region] = append(regionLoadBalancers[resource.Region], resource)
		}
	}

	wg := sync.WaitGroup{}
	errChan := make(chan error)
	wg.Add(len(regionLoadBalancers))

	for r, lb := range regionLoadBalancers {
		go func(region string, elbClient elbClient, ec2Client ec2Client, loadBalancers []*types.Resource) {
			defer wg.Done()
			if cfg.DryRun {
				for _, loadBalancer := range loadBalancers {
					log.Infof("[AWS] Dry-run set, load balancer and its target groups not deleted: %s in region: %s", loadBalancer.Name, region)
				}
				return
			}
			lbArns := make([]string, 0, len(loadBalancers))
			for _, loadBalancer := range loadBalancers {
				lbArns = append(lbArns, loadBalancer.ID)
			}
			_, errs := deleteLoadBalancersWithDependencies(elbClient, ec2Client, "N/A", region, lbArns)
			for _, err := range errs {
				errChan <- err
			}
		}(r, elbClients[r], ec2Clients[r], lb)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func (p awsProvider) DeleteDisks(volumes *types.DiskContainer) []error {
	log.Debug("[AWS] Delete volumes")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return deleteVolumes(p.cfg, p.GetCloudType(), ec2Clients, volumes.Get(p.GetCloudType()))
}

func (p awsProvider) GetImages() ([]*types.Image, error) {
	log.Debug("[AWS] Fetch images")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return getImages(p.GetCloudType(), ec2Clients)
}

func (p awsProvider) DeleteImages(images *types.ImageContainer) []error {
	log.Debug("[AWS] Delete images")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return deleteImages(p.cfg, p.GetCloudType(), ec2Clients, images.Get(p.GetCloudType()))
}

func (p awsProvider) StopInstances(instances *types.InstanceContainer) []error {
	log.Debug("[AWS] Stopping instances")
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return stopInstances(p.cfg, ec2Clients, p.getAutoScalingClientsByRegion(), instances.Get(p.GetCloudType()))
}

func stopInstances(cfg *config.Config, ec2Clients map[string]ec2Client, asgClients map[string]autoScalingClient, instances []*types.Instance) []error {
	regionInstances := map[string][]*types.Instance{}
	for _, instance := range instances {
		regionInstances[instance.Region] = append(regionInstances[instance.Region], instance)
	}
	log.Debugf("[AWS] Stopping instances: %v", regionInstances)

	wg := sync.WaitGroup{}
	wg.Add(len(regionInstances))
	errChan := make(chan error)

	for r, i := range regionInstances {
		go func(region string, instances []*types.Instance) {
			defer wg.Done()

			for i := 0; i < len(instances); i += awsBulkOperationSize {
				log.Infof("[AWS] Round %d for stop operation", (i/awsBulkOperationSize)+1)
				arrayEnd := i + awsBulkOperationSize
				if awsBulkOperationSize > len(instances[i:]) {
					arrayEnd = i + len(instances[i:])
				}

				instanceChunk := instances[i:arrayEnd]
				instIDNames, instanceIDs := getNameIDPairs(instanceChunk)
				log.Debugf("[AWS] Detecting auto scaling group for instances at %s (%d): %v", region, len(instanceIDs), instanceIDs)

				// We need to suspend the ASGs as it will terminate the stopped instances
				// Instances that are not part of an ASG are not returned
				asgInstances, err := asgClients[region].DescribeAutoScalingInstances(&autoscaling.DescribeAutoScalingInstancesInput{
					InstanceIds: instanceIDs,
				})
				if err != nil {
					// without knowing the ASGs they can't be suspended, and a stopped ASG instance would be terminated by its ASG,
					// so this chunk is not stopped; the next chunks are looked up on their own
					chunkNames := compactInstanceNames(instanceIDs, instIDNames)
					log.Errorf("[AWS] Failed to fetch the ASG instances in region: %s, the instances are not stopped: %s, err: %s", region, chunkNames, err)
					errChan <- fmt.Errorf("failed to stop instances %s in region %s, their auto scaling groups could not be looked up: %w", chunkNames, region, err)
					continue
				}

				for _, instance := range asgInstances.AutoScalingInstances {
					instanceId := instance.InstanceId
					compactInstanceName := fmt.Sprintf("%s:%s", *instanceId, instIDNames[*instanceId])
					log.Debugf("[AWS] The following instance is in an ASG and will be suspended in region %s: %s", region, compactInstanceName)

					if cfg.DryRun {
						log.Infof("[AWS] Dry-run set, ASG %s is not suspended for instance %s", aws.StringValue(instance.AutoScalingGroupName), compactInstanceName)
						continue
					}

					if _, err := asgClients[region].SuspendProcesses(&autoscaling.ScalingProcessQuery{
						AutoScalingGroupName: instance.AutoScalingGroupName,
						ScalingProcesses: []*string{
							&(&types.S{S: "Launch"}).S,
							&(&types.S{S: "HealthCheck"}).S,
							&(&types.S{S: "ReplaceUnhealthy"}).S,
							&(&types.S{S: "AZRebalance"}).S,
							&(&types.S{S: "AlarmNotification"}).S,
							&(&types.S{S: "ScheduledActions"}).S,
							&(&types.S{S: "AddToLoadBalancer"}).S,
							&(&types.S{S: "RemoveFromLoadBalancerLowPriority"}).S,
						},
					}); err != nil {
						log.Errorf("[AWS] Failed to suspend ASG %s for instance %s in region %s, the instance is not stopped, err: %s",
							aws.StringValue(instance.AutoScalingGroupName), compactInstanceName, region, err.Error())
						// Do not stop the instance if the ASG cannot be suspended otherwise the ASG will terminate the instance
						instanceIDs = removeInstance(instanceIDs, instanceId)
						errChan <- fmt.Errorf("failed to stop instance %s in region %s, its auto scaling group %s could not be suspended: %w",
							compactInstanceName, region, aws.StringValue(instance.AutoScalingGroupName), err)
					}
				}

				if len(instanceIDs) > 0 {
					var spotInstanceIDs []*string
					for _, inst := range instanceChunk {
						if inst.Ephemeral {
							// could be that the instance is already removed due to failed suspend API call
							if containsID(instanceIDs, &inst.ID) {
								log.Infof("[AWS] Spot instance will be terminated: %s:%s", inst.ID, instIDNames[inst.ID])
								spotInstanceIDs = append(spotInstanceIDs, &inst.ID)
								instanceIDs = removeInstance(instanceIDs, &inst.ID)
							}
						}
					}

					stopInstancesNames := compactInstanceNames(instanceIDs, instIDNames)
					if cfg.DryRun {
						log.Infof("[AWS] Dry-run set, instances are not stopped in region %s (%d): %v", region, len(instanceIDs), stopInstancesNames)
					} else {
						log.Infof("[AWS] Sending request to stop instances in region %s (%d): %v", region, len(instanceIDs), stopInstancesNames)
						if _, err := ec2Clients[region].StopInstances(&ec2.StopInstancesInput{InstanceIds: instanceIDs}); err != nil {
							errChan <- logError(fmt.Errorf("failed to stop instances %s in region %s: %w", stopInstancesNames, region, err))
						}
					}

					if len(spotInstanceIDs) > 0 {
						spotInstanceNames := compactInstanceNames(spotInstanceIDs, instIDNames)

						if cfg.DryRun {
							log.Infof("[AWS] Dry-run set, spot instances are not terminated in region %s (%d): %v", region, len(spotInstanceIDs), spotInstanceNames)
						} else {
							log.Infof("[AWS] Sending request to terminate spot instances in region %s (%d): %v", region, len(spotInstanceIDs), spotInstanceNames)
							if _, err := ec2Clients[region].TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: spotInstanceIDs}); err != nil {
								errChan <- logError(fmt.Errorf("failed to terminate spot instances %s in region %s: %w", spotInstanceNames, region, err))
							}
						}
					} else {
						log.Info("[AWS] There are not spot instances to terminate")
					}
				}
			}
		}(r, i)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func (p awsProvider) StopDatabases(databases *types.DatabaseContainer) []error {
	log.Debug("[AWS] Stopping databases")
	return stopDatabases(p.cfg, p.getRdsClientsByRegion(), databases.Get(p.GetCloudType()))
}

func stopDatabases(cfg *config.Config, rdsClients map[string]rdsClient, databases []*types.Database) []error {
	regionDatabases := map[string][]*types.Database{}
	for _, database := range databases {
		regionDatabases[database.Region] = append(regionDatabases[database.Region], database)
	}
	log.Debugf("[AWS] Stopping databases: %v", regionDatabases)

	wg := sync.WaitGroup{}
	wg.Add(len(regionDatabases))
	errChan := make(chan error)

	for r, db := range regionDatabases {
		go func(region string, databases []*types.Database) {
			defer wg.Done()
			for _, db := range databases {
				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, database is not stopped: %s", db.Name)
					continue
				}
				log.Infof("[AWS] Stop database: %s", db.Name)
				if _, err := rdsClients[region].StopDBInstance(&rds.StopDBInstanceInput{
					DBInstanceIdentifier: &db.Name,
				}); err != nil {
					errChan <- logError(fmt.Errorf("failed to stop database %s in region %s: %w", db.Name, region, err))
				}
			}
		}(r, db)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func deleteStacks(cfg *config.Config, cfClients map[string]cfClient, rdsClients map[string]rdsClient, ec2Clients map[string]ec2Client, elbClients map[string]elbClient, cloudWatchClients map[string]cloudWatchClient, stacks []*types.Stack) []error {
	regionStacks := map[string][]*types.Stack{}
	for _, stack := range stacks {
		regionStacks[stack.Region] = append(regionStacks[stack.Region], stack)
	}
	stacksJson, _ := json.MarshalIndent(regionStacks, "", "  ")
	log.Debugf("[AWS] Delete stacks: %s", stacksJson)

	wg := sync.WaitGroup{}
	errChan := make(chan error)

	for r, stacks := range regionStacks {
		wg.Add(len(stacks))

		for _, s := range stacks {
			go func(cfClient cfClient, rdsClient rdsClient, ec2Client ec2Client, elbClient elbClient, cloudWatchClient cloudWatchClient, region string, stack *types.Stack) {
				defer wg.Done()

				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, stack is not deleted: %s, region: %s", stack.Name, region)
				} else {
					switch stack.Metadata[METADATA_TYPE] {
					case TYPE_NATIVE:
						err := deleteNativeStack(ec2Client, elbClient, cloudWatchClient, region, stack)
						if err != nil {
							errChan <- err
						}
					case TYPE_CF:
						err := deleteCfStack(cfClient, rdsClient, ec2Client, elbClient, region, stack)
						if err != nil {
							errChan <- err
						}
					default:
						errChan <- fmt.Errorf("[AWS] Stack type %s (of stack %s in region %s) delete is not implemented", stack.Metadata[METADATA_TYPE], stack.ID, region)
					}
				}
			}(cfClients[r], rdsClients[r], ec2Clients[r], elbClients[r], cloudWatchClients[r], r, s)
		}
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func deleteNativeStack(ec2Client ec2Client, elbClient elbClient, cloudWatchClient cloudWatchClient, region string, stack *types.Stack) error {
	log.Infof("[AWS] Delete Native stack: %s, region: %s", stack.Name, region)

	instanceIds := getResourceList(stack.Metadata[METADATA_INSTANCES])

	if len(instanceIds) > 0 {
		_, err := ec2Client.TerminateInstances(&ec2.TerminateInstancesInput{
			InstanceIds: aws.StringSlice(instanceIds),
		})
		if err != nil {
			log.Errorf("[AWS] Failed to terminate instances: %s in stack: %s, err: %s", stack.Metadata[METADATA_INSTANCES], stack.ID, err)
			return err
		}

		err = ec2Client.WaitUntilInstanceTerminated(&ec2.DescribeInstancesInput{
			InstanceIds: aws.StringSlice(instanceIds),
		})
		if err != nil {
			log.Errorf("[AWS] Failed to wait for terminated instances: %s in stack: %s, err: %s", stack.Metadata[METADATA_INSTANCES], stack.ID, err)
			return err
		}
	}

	wg := sync.WaitGroup{}
	errChan := make(chan error)

	volumes := getResourceList(stack.Metadata[METADATA_VOLUMES])
	wg.Add(len(volumes))

	for _, v := range volumes {
		go func(volume string) {
			defer wg.Done()

			_, err := ec2Client.DeleteVolume(&ec2.DeleteVolumeInput{
				VolumeId: aws.String(volume),
			})
			if err != nil {
				log.Errorf("[AWS] Failed to delete volume: %s in stack: %s, err: %s", volume, stack.ID, err)
				errChan <- err
			}
		}(v)
	}

	securityGroups := getResourceList(stack.Metadata[METADATA_SECURITY_GROUPS])
	wg.Add(len(securityGroups))

	for _, sg := range securityGroups {
		go func(securityGroup string) {
			defer wg.Done()

			_, err := ec2Client.DeleteSecurityGroup(&ec2.DeleteSecurityGroupInput{
				GroupId: aws.String(securityGroup),
			})
			if err != nil {
				log.Errorf("[AWS] Failed to delete security group: %s in stack: %s, err: %s", securityGroup, stack.ID, err)
				errChan <- err
			}
		}(sg)
	}

	loadBalancers := getResourceList(stack.Metadata[METADATA_LOAD_BALANCERS])

	wg.Go(func() {
		_, errs := deleteLoadBalancersWithDependencies(elbClient, ec2Client, stack.ID, region, loadBalancers)
		for _, err := range errs {
			errChan <- err
		}
	})

	elasticIps := getResourceList(stack.Metadata[METADATA_ELASTIC_IPS])
	wg.Add(len(elasticIps))

	for _, i := range elasticIps {
		go func(ip string) {
			defer wg.Done()

			_, err := ec2Client.ReleaseAddress(&ec2.ReleaseAddressInput{
				AllocationId: aws.String(ip),
			})
			if err != nil {
				log.Errorf("[AWS] Failed to release elastic IP: %s in stack: %s, err: %s", ip, stack.ID, err)
				errChan <- err
			}
		}(i)
	}

	alarms := getResourceList(stack.Metadata[METADATA_ALARMS])
	if len(alarms) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()

			_, err := cloudWatchClient.DeleteAlarms(&cloudwatch.DeleteAlarmsInput{
				AlarmNames: aws.StringSlice(alarms),
			})
			if err != nil {
				log.Errorf("[AWS] Failed to delete alarms: %s in stack: %s, err: %s", stack.Metadata[METADATA_ALARMS], stack.ID, err)
				errChan <- err
			}
		}()
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	log.Infof("[AWS] Delete Native stack: %s, region: %s was successful", stack.Name, region)
	return nil
}

func getResourceList(resources string) []string {
	if resources != "" {
		return strings.Split(resources, ",")
	}
	return []string{}
}

func deleteCfStack(cfClient cfClient, rdsClient rdsClient, ec2Client ec2Client, elbClient elbClient, region string, stack *types.Stack) error {
	stackResources, err := cfClient.DescribeStackResources(&cloudformation.DescribeStackResourcesInput{
		StackName: &stack.Name,
	})
	if err != nil {
		log.Errorf("[AWS] Failed to fetch the CloudFormation stack resources for stack: %s, err: %s", stack.Name, err)
		return err
	}
	var resourceErr error
	retainResources := []*string{}
	for _, stackResource := range stackResources.StackResources {
		switch *stackResource.ResourceType {
		case "AWS::RDS::DBInstance":
			if *stackResource.ResourceStatus != cloudformation.ResourceStatusDeleteComplete {
				var dbExists bool
				dbExists, resourceErr = disableDbDeleteProtection(rdsClient, stack.Name, *stackResource.PhysicalResourceId, region)
				if !dbExists {
					retainResources = append(retainResources, stackResource.LogicalResourceId)
				}
			}
		case "AWS::EC2::VPC":
			resourceErr = deleteVpcWithDependencies(ec2Client, stack.Name, *stackResource.PhysicalResourceId, region)
		case "AWS::ElasticLoadBalancingV2::LoadBalancer":
			if *stackResource.ResourceStatus != cloudformation.ResourceStatusDeleteComplete {
				notFound, errs := deleteLoadBalancersWithDependencies(elbClient, ec2Client, stack.Name, region, []string{*stackResource.PhysicalResourceId})
				if len(notFound) > 0 {
					retainResources = append(retainResources, stackResource.LogicalResourceId)
				}
				resourceErr = errors.Join(errs...)
			}
		}

		if resourceErr != nil {
			log.Warnf("[AWS] Failed to delete resource of CloudFormation stack: %s, err: %s", stack.Name, resourceErr)
		}
	}

	log.Infof("[AWS] Delete CloudFormation stack: %s, region: %s", stack.Name, region)
	deleteStackInput := &cloudformation.DeleteStackInput{
		StackName: &stack.Name,
	}
	if stack.State == types.Failed {
		deleteStackInput.SetRetainResources(retainResources)
	}
	if _, err := cfClient.DeleteStack(deleteStackInput); err != nil {
		log.Errorf("[AWS] Failed to start deletion of CloudFormation stack: %s, err: %s", stack.Name, err)
		return err
	}
	describeStacksInput := &cloudformation.DescribeStacksInput{StackName: &stack.Name}
	if err := cfClient.WaitUntilStackDeleteComplete(describeStacksInput); err != nil {
		stacks, describeErr := cfClient.DescribeStacks(describeStacksInput)
		if describeErr != nil {
			log.Warnf("[AWS] Failed to describe stack: %s, region: %s for status, err: %s", stack.Name, region, describeErr)
		} else if stacks != nil && len(stacks.Stacks) > 0 {
			cfStack := stacks.Stacks[0]
			err = fmt.Errorf("[AWS] Cloudformation stack: %s, region: %s, is in status %s with reason: %s",
				aws.StringValue(cfStack.StackName), region, aws.StringValue(cfStack.StackStatus), aws.StringValue(cfStack.StackStatusReason))
		}
		log.Errorf("[AWS] Failed to wait for delete complete of CloudFormation stack: %s, err: %s", stack.Name, err)
		return err
	}
	log.Infof("[AWS] Delete CloudFormation stack: %s, region: %s was successful", stack.Name, region)
	return nil
}

func disableDbDeleteProtection(rdsClient rdsClient, stackName string, dbInstanceId string, region string) (dbExists bool, err error) {
	log.Infof("[AWS] Disabling DeletionProtection for DB instance: %s in stack: %s, region: %s", dbInstanceId, stackName, region)

	_, err = rdsClient.ModifyDBInstance(&rds.ModifyDBInstanceInput{
		DBInstanceIdentifier: &dbInstanceId,
		DeletionProtection:   aws.Bool(false),
	})
	if err != nil {
		log.Errorf("[AWS] Failed to disable DeletionProtection on db instance: %s in stack: %s, err: %s", dbInstanceId, stackName, err)
		if strings.Contains(err.Error(), "DB instance not found") {
			return false, nil
		}
	}
	return true, err
}

// removableRequesterManagedEniTypes are requester-managed ENIs whose owners (NAT gateways,
// VPC endpoints) are deleted by deleteVpcWithDependencies, so they do not block the deletion.
var removableRequesterManagedEniTypes = map[string]bool{
	"natGateway":                     true,
	"nat_gateway":                    true,
	"vpc_endpoint":                   true,
	"gateway_load_balancer_endpoint": true,
}

// findVpcBlockers lists the dependencies of the VPC that this tool cannot remove (primary ENIs
// of instances, requester-managed ENIs, ENIs owned by or attached by other accounts, endpoints
// managed by their service) and returns a human-readable reason for each of them. It runs in
// dry-run too, so the skips are visible before anything is deleted.
func findVpcBlockers(ec2Client ec2Client, vpcId, accountID string) ([]string, error) {
	vpcIdFilter := &ec2.Filter{}
	vpcIdFilter.SetName("vpc-id")
	vpcIdFilter.SetValues([]*string{&vpcId})
	input := &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	}

	var blockers []string
	for {
		output, err := ec2Client.DescribeNetworkInterfaces(input)
		if err != nil {
			return nil, err
		}
		for _, eni := range output.NetworkInterfaces {
			eniId := aws.StringValue(eni.NetworkInterfaceId)
			switch {
			case eni.Attachment != nil && aws.StringValue(eni.Attachment.InstanceId) != "":
				blockers = append(blockers, fmt.Sprintf("network interface %s is attached to instance %s", eniId, aws.StringValue(eni.Attachment.InstanceId)))
			case aws.BoolValue(eni.RequesterManaged) && !removableRequesterManagedEniTypes[aws.StringValue(eni.InterfaceType)]:
				blockers = append(blockers, fmt.Sprintf("network interface %s is requester-managed (type: %s, description: %s)", eniId, aws.StringValue(eni.InterfaceType), aws.StringValue(eni.Description)))
			case accountID == "":
			case aws.StringValue(eni.OwnerId) != accountID:
				blockers = append(blockers, fmt.Sprintf("network interface %s is owned by account %s", eniId, aws.StringValue(eni.OwnerId)))
			case aws.BoolValue(eni.RequesterManaged):
				// Our own NAT gateway or endpoint interface, deleteVpcWithDependencies removes it.
				// Its attachment belongs to an AWS service account, so the check below must not
				// block on it.
			case eni.Attachment != nil && aws.StringValue(eni.Attachment.InstanceOwnerId) != "" && aws.StringValue(eni.Attachment.InstanceOwnerId) != accountID:
				// Detaching such an interface fails with AuthFailure even though we own it.
				blockers = append(blockers, fmt.Sprintf("network interface %s is attached by account %s", eniId, aws.StringValue(eni.Attachment.InstanceOwnerId)))
			}
		}
		if token := aws.StringValue(output.NextToken); token != "" {
			input.SetNextToken(token)
		} else {
			break
		}
	}

	endpointsInput := &ec2.DescribeVpcEndpointsInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	}
	for {
		output, err := ec2Client.DescribeVpcEndpoints(endpointsInput)
		if err != nil {
			return nil, err
		}
		for _, vpcEndpoint := range output.VpcEndpoints {
			if aws.BoolValue(vpcEndpoint.RequesterManaged) {
				blockers = append(blockers, fmt.Sprintf("endpoint %s is managed by its service", aws.StringValue(vpcEndpoint.VpcEndpointId)))
			}
		}
		if token := aws.StringValue(output.NextToken); token != "" {
			endpointsInput.SetNextToken(token)
		} else {
			break
		}
	}
	return blockers, nil
}

/**
 * CloudFormation is not able to delete a VPC if it has dependencies, so we have to delete them manually.
 */
func deleteVpcWithDependencies(ec2Client ec2Client, stackName string, vpcId string, region string) error {
	log.Infof("[AWS] Deleting endpoints of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	vpcIdFilter := &ec2.Filter{}
	vpcIdFilter.SetName("vpc-id")
	vpcIdFilter.SetValues([]*string{&vpcId})
	vpcEndpoints, err := ec2Client.DescribeVpcEndpoints(&ec2.DescribeVpcEndpointsInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list endpoints of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}

	vpcEndpointIds := []*string{}
	eniBackedEndpoints := 0
	serviceManagedEndpoints := []string{}
	for _, vpcEndpoint := range vpcEndpoints.VpcEndpoints {
		// Endpoints created by their service cannot be deleted by us, so the VPC stays. deleteVpcs
		// reports these as blockers already, this covers the CloudFormation stack path.
		if aws.BoolValue(vpcEndpoint.RequesterManaged) {
			serviceManagedEndpoints = append(serviceManagedEndpoints, aws.StringValue(vpcEndpoint.VpcEndpointId))
			continue
		}
		vpcEndpointIds = append(vpcEndpointIds, vpcEndpoint.VpcEndpointId)
		// Gateway endpoints (S3, DynamoDB) are route table entries without network interfaces,
		// every other endpoint type is backed by a requester-managed network interface.
		if aws.StringValue(vpcEndpoint.VpcEndpointType) != ec2.VpcEndpointTypeGateway {
			eniBackedEndpoints++
		}
	}
	if len(serviceManagedEndpoints) > 0 {
		log.Warnf("[AWS] Skipping VPC: %s in stack: %s, it has endpoints managed by their service that cannot be deleted: %s",
			vpcId, stackName, strings.Join(serviceManagedEndpoints, ","))
		return nil
	}
	if len(vpcEndpointIds) > 0 {
		log.Debugf("[AWS] Deleting %d endpoints of VPC %s", len(vpcEndpointIds), vpcId)

		deleteEndpointsOutput, err := ec2Client.DeleteVpcEndpoints(&ec2.DeleteVpcEndpointsInput{
			VpcEndpointIds: vpcEndpointIds,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete endpoints of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
			return err
		}
		// Endpoint deletion fails per endpoint, without an error on the call itself.
		for _, unsuccessful := range deleteEndpointsOutput.Unsuccessful {
			message := ""
			if unsuccessful.Error != nil {
				message = aws.StringValue(unsuccessful.Error.Message)
			}
			log.Errorf("[AWS] Failed to delete endpoint: %s of VPC: %s in stack: %s, err: %s",
				aws.StringValue(unsuccessful.ResourceId), vpcId, stackName, message)
		}
		if count := len(deleteEndpointsOutput.Unsuccessful); count > 0 {
			return fmt.Errorf("failed to delete %d endpoints of VPC: %s", count, vpcId)
		}
	}

	log.Infof("[AWS] Deleting NAT gateways of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	// Deleted NAT gateways stay visible for about an hour, so only the ones that still hold a
	// network interface are of interest here.
	natGatewayStateFilter := &ec2.Filter{}
	natGatewayStateFilter.SetName("state")
	natGatewayStateFilter.SetValues(aws.StringSlice([]string{
		ec2.NatGatewayStatePending,
		ec2.NatGatewayStateAvailable,
		ec2.NatGatewayStateDeleting,
	}))
	natGateways, err := ec2Client.DescribeNatGateways(&ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{vpcIdFilter, natGatewayStateFilter},
	})

	if err != nil {
		log.Errorf("[AWS] Failed to list NAT gateways of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}
	for _, natGateway := range natGateways.NatGateways {
		if aws.StringValue(natGateway.State) == ec2.NatGatewayStateDeleting {
			log.Debugf("[AWS] NAT gateway: %s of VPC: %s is already being deleted", aws.StringValue(natGateway.NatGatewayId), vpcId)
			continue
		}
		_, err = ec2Client.DeleteNatGateway(&ec2.DeleteNatGatewayInput{
			NatGatewayId: natGateway.NatGatewayId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete NAT gateway: %s in VPC: %s, stack: %s, err: %s", *natGateway.NatGatewayId, vpcId, stackName, err)
			return err
		}
	}

	// Endpoint and NAT gateway deletion is asynchronous and their requester-managed network
	// interfaces stay in use for minutes. Detaching those is not permitted, and the internet
	// gateway and the subnets cannot be deleted either while they exist, so the rest of the VPC
	// is deleted on a later run instead of failing with an error now.
	if eniBackedEndpoints > 0 || len(natGateways.NatGateways) > 0 {
		log.Warnf("[AWS] Deletion of %d endpoints and %d NAT gateways of VPC: %s in stack: %s started, the VPC is deleted on a later run once their network interfaces are released",
			eniBackedEndpoints, len(natGateways.NatGateways), vpcId, stackName)
		return nil
	}

	log.Infof("[AWS] Deleting network interface IDs of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	networkInterfaceIds, err := ec2Client.DescribeNetworkInterfaces(&ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})

	if err != nil {
		log.Errorf("[AWS] Failed to list network interface IDs of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}
	for _, eni := range networkInterfaceIds.NetworkInterfaces {
		if eni.Attachment != nil && eni.Attachment.AttachmentId != nil {
			_, err = ec2Client.DetachNetworkInterface(&ec2.DetachNetworkInterfaceInput{
				AttachmentId: eni.Attachment.AttachmentId,
				Force:        aws.Bool(true),
			})
			if err != nil {
				log.Errorf("[AWS] Failed to detach network interface ID: %s in VPC: %s, stack: %s, err: %s", *eni.NetworkInterfaceId, vpcId, stackName, err)
				return err
			}
		}
		_, err = ec2Client.DeleteNetworkInterface(&ec2.DeleteNetworkInterfaceInput{
			NetworkInterfaceId: eni.NetworkInterfaceId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete network interface ID: %s in VPC: %s, stack: %s, err: %s", *eni.NetworkInterfaceId, vpcId, stackName, err)
			return err
		}
	}

	log.Infof("[AWS] Deleting internet gateways of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	attachmentVpcIdFilter := &ec2.Filter{}
	attachmentVpcIdFilter.SetName("attachment.vpc-id")
	attachmentVpcIdFilter.SetValues([]*string{&vpcId})
	igws, err := ec2Client.DescribeInternetGateways(&ec2.DescribeInternetGatewaysInput{
		Filters: []*ec2.Filter{attachmentVpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list internet gateways of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}

	for _, igw := range igws.InternetGateways {
		_, err = ec2Client.DetachInternetGateway(&ec2.DetachInternetGatewayInput{
			InternetGatewayId: igw.InternetGatewayId,
			VpcId:             &vpcId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to detach internet gateway: %s in VPC: %s, stack: %s, err: %s", *igw.InternetGatewayId, vpcId, stackName, err)
			return err
		}

		_, err = ec2Client.DeleteInternetGateway(&ec2.DeleteInternetGatewayInput{
			InternetGatewayId: igw.InternetGatewayId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete internet gateway: %s in VPC: %s, stack: %s, err: %s", *igw.InternetGatewayId, vpcId, stackName, err)
			return err
		}
	}

	log.Infof("[AWS] Deleting egress-only internet gateways of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	eigws, err := ec2Client.DescribeEgressOnlyInternetGateways(&ec2.DescribeEgressOnlyInternetGatewaysInput{
		Filters: []*ec2.Filter{attachmentVpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list egress-only internet gateways of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}

	for _, eigw := range eigws.EgressOnlyInternetGateways {
		_, err = ec2Client.DeleteEgressOnlyInternetGateway(&ec2.DeleteEgressOnlyInternetGatewayInput{
			EgressOnlyInternetGatewayId: eigw.EgressOnlyInternetGatewayId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete egress-only internet gateway: %s in VPC: %s, stack: %s, err: %s", *eigw.EgressOnlyInternetGatewayId, vpcId, stackName, err)
			return err
		}
	}

	log.Infof("[AWS] Deleting route tables of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	rts, err := ec2Client.DescribeRouteTables(&ec2.DescribeRouteTablesInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list route tables of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}

	for _, rt := range rts.RouteTables {
		isMain := false
		for _, assoc := range rt.Associations {
			if assoc.Main != nil && *assoc.Main {
				isMain = true
				break
			}
		}
		if !isMain {
			for _, assoc := range rt.Associations {
				if assoc.RouteTableAssociationId != nil && (assoc.Main == nil || !*assoc.Main) {
					_, err := ec2Client.DisassociateRouteTable(&ec2.DisassociateRouteTableInput{
						AssociationId: assoc.RouteTableAssociationId,
					})
					if err != nil {
						log.Errorf("[AWS] Failed to disassociate route table: %s in VPC: %s, stack: %s, err: %s", *rt.RouteTableId, vpcId, stackName, err)
						return err
					}
				}
			}
			_, err := ec2Client.DeleteRouteTable(&ec2.DeleteRouteTableInput{
				RouteTableId: rt.RouteTableId,
			})
			if err != nil {
				log.Errorf("[AWS] Failed to delete route table: %s in VPC: %s, stack: %s, err: %s", *rt.RouteTableId, vpcId, stackName, err)
				return err
			}
		}
	}

	log.Infof("[AWS] Deleting subnets of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	subnets, err := ec2Client.DescribeSubnets(&ec2.DescribeSubnetsInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list subnets of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}
	for _, subnet := range subnets.Subnets {
		_, err = ec2Client.DeleteSubnet(&ec2.DeleteSubnetInput{
			SubnetId: subnet.SubnetId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete subnet: %s in VPC: %s, stack: %s, err: %s", *subnet.SubnetId, vpcId, stackName, err)
			return err
		}
	}

	acls, err := ec2Client.DescribeNetworkAcls(&ec2.DescribeNetworkAclsInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list network ACLs of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}

	for _, acl := range acls.NetworkAcls {
		if !*acl.IsDefault {
			_, err := ec2Client.DeleteNetworkAcl(&ec2.DeleteNetworkAclInput{
				NetworkAclId: acl.NetworkAclId,
			})
			if err != nil {
				log.Errorf("[AWS] Failed to delete network ACL: %s in VPC: %s, stack: %s, err: %s", *acl.NetworkAclId, vpcId, stackName, err)
				return err
			}
		}
	}

	log.Infof("[AWS] Deleting security groups of VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	securityGroups, err := ec2Client.DescribeSecurityGroups(&ec2.DescribeSecurityGroupsInput{
		Filters: []*ec2.Filter{vpcIdFilter},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to list security groups of VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
		return err
	}
	for _, securityGroup := range securityGroups.SecurityGroups {
		if len(securityGroup.IpPermissions) > 0 {
			_, err := ec2Client.RevokeSecurityGroupIngress(&ec2.RevokeSecurityGroupIngressInput{
				GroupId:       securityGroup.GroupId,
				IpPermissions: securityGroup.IpPermissions,
			})
			if err != nil {
				log.Errorf("[AWS] Failed to revoke ingress rules for security group: %s in VPC: %s, stack: %s, err: %s", *securityGroup.GroupId, vpcId, stackName, err)
				return err
			}
		}
		if len(securityGroup.IpPermissionsEgress) > 0 {
			_, err := ec2Client.RevokeSecurityGroupEgress(&ec2.RevokeSecurityGroupEgressInput{
				GroupId:       securityGroup.GroupId,
				IpPermissions: securityGroup.IpPermissionsEgress,
			})
			if err != nil {
				log.Errorf("[AWS] Failed to revoke egress rules for security group: %s in VPC: %s, stack: %s, err: %s", *securityGroup.GroupId, vpcId, stackName, err)
				return err
			}
		}
	}
	for _, securityGroup := range securityGroups.SecurityGroups {
		if *securityGroup.GroupName == "default" {
			continue
		}
		_, err = ec2Client.DeleteSecurityGroup(&ec2.DeleteSecurityGroupInput{
			GroupId: securityGroup.GroupId,
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete security group: %s in VPC: %s, stack: %s, err: %s", *securityGroup.GroupId, vpcId, stackName, err)
			return err
		}
	}

	log.Infof("[AWS] Deleting VPC: %s in stack: %s, region: %s", vpcId, stackName, region)

	_, err = ec2Client.DeleteVpc(&ec2.DeleteVpcInput{
		VpcId: &vpcId,
	})
	if err != nil {
		// a VPC that is already gone is not a failure, any other error is, including one that is not an AWS error
		if awsErr, ok := err.(awserr.Error); !ok || awsErr.Code() != "InvalidVpcID.NotFound" {
			log.Errorf("[AWS] Failed to delete VPC: %s in stack: %s, err: %s", vpcId, stackName, err)
			return err
		}
	}

	return nil
}

func disableElbDeleteProtection(elbClient elbClient, stackName string, elbArn string, region string) (elbExists bool, err error) {
	log.Infof("[AWS] Disabling DeletionProtection for ELB: %s in stack: %s, region: %s", elbArn, stackName, region)

	deletionProtection := &elb.LoadBalancerAttribute{}
	deletionProtection.SetKey("deletion_protection.enabled")
	deletionProtection.SetValue("false")
	_, err = elbClient.ModifyLoadBalancerAttributes(&elb.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: aws.String(elbArn),
		Attributes:      []*elb.LoadBalancerAttribute{deletionProtection},
	})
	if err != nil {
		log.Errorf("[AWS] Failed to disable DeletionProtection on ELB: %s in stack: %s, err: %s", elbArn, stackName, err)
		if strings.Contains(err.Error(), "ELB not found") {
			return false, nil
		}
	}
	return true, err
}

func deleteLoadBalancer(elbClient elbClient, stackName string, elbArn string, region string) error {
	log.Infof("[AWS] Deleting load balancer: %s in stack: %s, region: %s", elbArn, stackName, region)

	_, err := elbClient.DeleteLoadBalancer(&elb.DeleteLoadBalancerInput{
		LoadBalancerArn: aws.String(elbArn),
	})
	if err != nil {
		log.Errorf("[AWS] Failed to delete load balancer: %s in stack: %s, err: %s", elbArn, stackName, err)
	}
	return err
}

// deleteLoadBalancersWithDependencies is the single place that deletes load balancers of a region together with
// everything they depend on. For each load balancer it disables deletion protection, removes the VPC endpoint services
// using it and deletes the load balancer; afterwards the target groups of the deleted load balancers are
// deleted, except those still attached to a load balancer outside of this set.
// Returns the ARNs of load balancers that no longer exist and the errors encountered.
func deleteLoadBalancersWithDependencies(elbClient elbClient, ec2Client ec2Client, stackName string, region string, lbArns []string) (notFound []string, errs []error) {
	deletedLbArns := map[string]bool{}
	targetGroupsToDelete := map[string]*elb.TargetGroup{}
	var endpointServices map[string][]*string
	endpointServicesListed := false
	for _, lbArn := range lbArns {
		elbExists, err := disableElbDeleteProtection(elbClient, stackName, lbArn, region)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !elbExists {
			notFound = append(notFound, lbArn)
			continue
		}
		if !endpointServicesListed {
			endpointServicesListed = true
			if endpointServices, err = listEndpointServicesByLoadBalancer(ec2Client); err != nil {
				log.Errorf("[AWS] Failed to list endpoint services in region: %s, stack: %s, err: %s", region, stackName, err)
				errs = append(errs, err)
			}
		}
		errs = append(errs, deleteEndpointServices(ec2Client, stackName, lbArn, region, endpointServices[lbArn])...)
		targetGroups, tgErr := getTargetGroupsOfLoadBalancer(elbClient, lbArn, region)
		if tgErr != nil {
			log.Errorf("[AWS] Failed to list target groups of load balancer: %s in region: %s, err: %s", lbArn, region, tgErr)
			errs = append(errs, tgErr)
		}
		if err := deleteLoadBalancer(elbClient, stackName, lbArn, region); err != nil {
			errs = append(errs, err)
			continue
		}
		deletedLbArns[lbArn] = true
		for _, targetGroup := range targetGroups {
			targetGroupsToDelete[aws.StringValue(targetGroup.TargetGroupArn)] = targetGroup
		}
	}
	for targetGroupArn, targetGroup := range targetGroupsToDelete {
		if sharedLbArn := findSurvivingLoadBalancer(targetGroup.LoadBalancerArns, deletedLbArns); sharedLbArn != "" {
			log.Infof("[AWS] Skipping deletion of target group: %s in region: %s, it is still attached to load balancer: %s", targetGroupArn, region, sharedLbArn)
			continue
		}
		if err := deleteTargetGroup(elbClient, targetGroupArn, region); err != nil {
			errs = append(errs, err)
		}
	}
	return notFound, errs
}

// listEndpointServicesByLoadBalancer returns the IDs of the VPC endpoint services of the region keyed by the ARNs of
// the network load balancers they use.
func listEndpointServicesByLoadBalancer(ec2Client ec2Client) (map[string][]*string, error) {
	servicesByLb := map[string][]*string{}
	input := &ec2.DescribeVpcEndpointServiceConfigurationsInput{}
	for {
		out, err := ec2Client.DescribeVpcEndpointServiceConfigurations(input)
		if err != nil {
			return nil, err
		}
		for _, endpointService := range out.ServiceConfigurations {
			for _, lbArn := range endpointService.NetworkLoadBalancerArns {
				arn := aws.StringValue(lbArn)
				servicesByLb[arn] = append(servicesByLb[arn], endpointService.ServiceId)
			}
		}
		if token := aws.StringValue(out.NextToken); token != "" {
			input.SetNextToken(token)
		} else {
			break
		}
	}
	return servicesByLb, nil
}

// deleteEndpointServices deletes the given VPC endpoint services of a load balancer.
func deleteEndpointServices(ec2Client ec2Client, stackName, lbArn, region string, serviceIDs []*string) []error {
	var errs []error
	for _, serviceID := range serviceIDs {
		log.Infof("[AWS] Deleting endpoint service: %s of load balancer: %s in stack: %s, region: %s", aws.StringValue(serviceID), lbArn, stackName, region)
		_, err := ec2Client.DeleteVpcEndpointServiceConfigurations(&ec2.DeleteVpcEndpointServiceConfigurationsInput{
			ServiceIds: []*string{serviceID},
		})
		if err != nil {
			log.Errorf("[AWS] Failed to delete endpoint service: %s of load balancer: %s in stack: %s, err: %s", aws.StringValue(serviceID), lbArn, stackName, err)
			errs = append(errs, err)
		}
	}
	return errs
}

// targetGroupDeleteRetryDelay is the base delay between target group deletion attempts, multiplied by the attempt number.
var targetGroupDeleteRetryDelay = 2 * time.Second

const targetGroupDeleteMaxAttempts = 5

func getTargetGroupsOfLoadBalancer(elbClient elbClient, elbArn string, region string) ([]*elb.TargetGroup, error) {
	log.Debugf("[AWS] Fetching target groups of load balancer: %s in region: %s", elbArn, region)
	input := &elb.DescribeTargetGroupsInput{
		LoadBalancerArn: aws.String(elbArn),
	}
	var targetGroups []*elb.TargetGroup
	for {
		out, err := elbClient.DescribeTargetGroups(input)
		if err != nil {
			return nil, err
		}
		targetGroups = append(targetGroups, out.TargetGroups...)
		if token := aws.StringValue(out.NextMarker); token != "" {
			input.SetMarker(token)
		} else {
			break
		}
	}
	return targetGroups, nil
}

// findSurvivingLoadBalancer returns the first load balancer ARN that is not being deleted, or empty string if none.
func findSurvivingLoadBalancer(lbArns []*string, deletedLbArns map[string]bool) string {
	for _, lbArn := range lbArns {
		if arn := aws.StringValue(lbArn); !deletedLbArns[arn] {
			return arn
		}
	}
	return ""
}

func deleteTargetGroup(elbClient elbClient, targetGroupArn string, region string) error {
	log.Infof("[AWS] Deleting target group: %s, region: %s", targetGroupArn, region)

	var err error
	for attempt := 1; attempt <= targetGroupDeleteMaxAttempts; attempt++ {
		_, err = elbClient.DeleteTargetGroup(&elb.DeleteTargetGroupInput{
			TargetGroupArn: aws.String(targetGroupArn),
		})
		if err == nil {
			return nil
		}
		awsErr, ok := err.(awserr.Error)
		if !ok {
			break
		}
		if awsErr.Code() == elb.ErrCodeTargetGroupNotFoundException {
			log.Infof("[AWS] Target group: %s in region: %s is already deleted", targetGroupArn, region)
			return nil
		}
		if awsErr.Code() != elb.ErrCodeResourceInUseException || attempt == targetGroupDeleteMaxAttempts {
			break
		}
		log.Debugf("[AWS] Target group: %s in region: %s is still in use, retrying (attempt %d/%d)", targetGroupArn, region, attempt, targetGroupDeleteMaxAttempts)
		time.Sleep(targetGroupDeleteRetryDelay * time.Duration(attempt))
	}
	log.Errorf("[AWS] Failed to delete target group: %s in region: %s, err: %s", targetGroupArn, region, err)
	return err
}

func deleteVolumes(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client, volumes []*types.Disk) []error {
	regionVolumes := map[string][]*types.Disk{}
	for _, vol := range volumes {
		if vol.CloudType == cloudType {
			regionVolumes[vol.Region] = append(regionVolumes[vol.Region], vol)
		}
	}
	log.Debugf("[AWS] Delete volumes: %v", regionVolumes)

	wg := sync.WaitGroup{}
	wg.Add(len(regionVolumes))
	errChan := make(chan error)

	for r, v := range regionVolumes {
		go func(ec2Client ec2Client, region string, volumes []*types.Disk) {
			defer wg.Done()

			for _, vol := range volumes {
				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, volume is not deleted: %s:%s, region: %s", vol.Name, vol.ID, region)
				} else {
					log.Infof("[AWS] Initiate delete volume: %s:%s", vol.Name, vol.ID)
					var detachError error
					if vol.State == types.InUse {
						log.Infof("[AWS] Volume %s:%s is in-use, trying to detach", vol.Name, vol.ID)
						if _, detachError = ec2Client.DetachVolume(&ec2.DetachVolumeInput{VolumeId: &vol.ID}); detachError == nil {
							detachError = waitForVolumeUnusedState(cfg, cloudType, ec2Client, vol)
						}
					}

					if detachError != nil {
						log.Errorf("[AWS] Skip volume %s:%s in region %s as it can not be detached by [%s].", vol.Name, vol.ID, region, detachError)
						errChan <- fmt.Errorf("failed to delete volume %s:%s in region %s, it could not be detached: %w", vol.Name, vol.ID, region, detachError)
						continue
					}
					log.Infof("[AWS] Delete volume: %s:%s", vol.Name, vol.ID)
					if _, err := ec2Client.DeleteVolume(&ec2.DeleteVolumeInput{VolumeId: &vol.ID}); err != nil {
						errChan <- logError(fmt.Errorf("failed to delete volume %s:%s in region %s: %w", vol.Name, vol.ID, region, err))
					}
				}
			}
		}(ec2Clients[r], r, v)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func waitForVolumeUnusedState(cfg *config.Config, cloudType types.CloudType, ec2Client ec2Client, vol *types.Disk) error {
	log.Infof("[AWS] Waiting for Volume %s:%s 'available' state...", vol.Name, vol.ID)
	//Polling state max 10 times with 1 sec interval
	var counter int = 0
	d, e := getDisk(cfg, cloudType, ec2Client, vol.ID)
	for e == nil && d.State != types.Unused && counter < 10 {
		time.Sleep(1 * time.Second)
		d, e = getDisk(cfg, cloudType, ec2Client, vol.ID)
		counter++
	}
	if e != nil {
		return errors.New(fmt.Sprintf("Detach verification failed: %s", e))
	} else if d.State != types.Unused {
		return errors.New(fmt.Sprintf("Detach verification failed, disk state is: %s", d.State))
	} else {
		log.Infof("[AWS] Volume %s:%s is detached so it can be deleted.", vol.Name, vol.ID)
	}
	return nil
}

func deleteImages(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client, images []*types.Image) []error {
	regionImages := map[string][]*types.Image{}
	for _, image := range images {
		if image.CloudType == cloudType {
			regionImages[image.Region] = append(regionImages[image.Region], image)
		}
	}
	log.Debugf("[AWS] Delete images: %v", regionImages)

	wg := sync.WaitGroup{}
	wg.Add(len(regionImages))
	errChan := make(chan error)
	sem := make(chan bool, 10)

	for r, v := range regionImages {
		go func(ec2Client ec2Client, region string, images []*types.Image) {
			sem <- true
			defer func() {
				wg.Done()
				<-sem
			}()

			for _, image := range images {
				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, image is not deleted: %s:%s, region: %s", image.Name, image.ID, region)
				} else {
					log.Infof("[AWS] Delete image: %s:%s", image.Name, image.ID)
					if _, err := ec2Client.DeregisterImage(&ec2.DeregisterImageInput{ImageId: &image.ID}); err != nil {
						log.Errorf("[AWS] Unable to delete image: %s in region %s because: %s", image.ID, region, err.Error())
						errChan <- fmt.Errorf("failed to delete image %s:%s in region %s: %w", image.Name, image.ID, region, err)
					}
				}
			}
		}(ec2Clients[r], r, v)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errs
}

func (p awsProvider) GetAccesses() ([]*types.Access, error) {
	log.Debug("[AWS] Fetching users")
	return getAccesses(p.GetCloudType(), p.iamClient)
}

func (p awsProvider) GetAlerts() ([]*types.Alert, error) {
	log.Debug("[AWS] Fetch alerts")
	cloudWatchClients := p.getCloudWatchClientsByRegion()
	ec2Clients, _ := p.getEc2AndCTClientsByRegion()
	return getAlerts(p.GetCloudType(), cloudWatchClients, ec2Clients)
}

func (p awsProvider) DeleteAlerts(alertContainer *types.AlertContainer) []error {
	log.Debug("[AWS] Delete alerts")
	cloudWatchClients := p.getCloudWatchClientsByRegion()
	return deleteAlerts(p.cfg, cloudWatchClients, alertContainer.Get(p.GetCloudType()))
}

func (p awsProvider) GetStorages() ([]*types.Storage, error) {
	log.Debug("[AWS] Get storages")
	s3Clients := p.getCloudS3ClientsByRegion()
	return getStorages(p.cfg, s3Clients)
}

func getStorages(cfg *config.Config, s3Clients map[string]s3Client) ([]*types.Storage, error) {
	storages := []*types.Storage{}
	input := &s3.ListBucketsInput{}
	listBucketsOutput, listBucketsErr := s3Clients[DEFAULT_REGION].(s3Client).ListBuckets(input)
	if listBucketsErr != nil {
		log.Errorf("[AWS] Failed to fetch S3 buckets: %s", listBucketsErr)
		return nil, listBucketsErr
	} else {
		for _, bucket := range listBucketsOutput.Buckets {
			locationInput := &s3.GetBucketLocationInput{
				Bucket: bucket.Name,
			}
			locationOutput, locationErr := s3Clients[DEFAULT_REGION].(s3Client).GetBucketLocation(locationInput)
			if locationErr != nil {
				log.Errorf("[AWS] Failed to fetch the location for S3 bucket: %s", locationErr)
				return nil, locationErr
			}
			// An empty location means us-east-1, the legacy "EU" location means eu-west-1
			bucketLocation := s3.NormalizeBucketLocation(aws.StringValue(locationOutput.LocationConstraint))

			regionClient, ok := s3Clients[bucketLocation]
			if !ok {
				log.Infof("[AWS] Skipping S3 bucket %s, its region %s is excluded or not enabled", *bucket.Name, bucketLocation)
				continue
			}
			// The tags carry the ignore label and the owner, so a bucket whose tags cannot be read must not be returned
			tags, tagsErr := getBucketTags(regionClient, *bucket.Name)
			if tagsErr != nil {
				log.Errorf("[AWS] Failed to fetch the tags of S3 bucket %s: %s", *bucket.Name, tagsErr)
				return nil, tagsErr
			}

			storage := &types.Storage{
				Name:      *bucket.Name,
				Created:   *bucket.CreationDate,
				CloudType: types.AWS,
				Region:    bucketLocation,
				Tags:      tags,
				Owner:     tags[cfg.OwnerLabel],
			}
			storages = append(storages, storage)
		}
	}
	return storages, nil
}

// getBucketTags returns the tags of the bucket, a bucket without tags has an empty tag set.
func getBucketTags(s3Client s3Client, bucketName string) (types.Tags, error) {
	tagging, err := s3Client.GetBucketTagging(&s3.GetBucketTaggingInput{Bucket: aws.String(bucketName)})
	if err != nil {
		if awsErr, ok := err.(awserr.Error); ok && awsErr.Code() == "NoSuchTagSet" {
			return types.Tags{}, nil
		}
		return nil, err
	}
	tags := types.Tags{}
	for _, tag := range tagging.TagSet {
		tags[aws.StringValue(tag.Key)] = aws.StringValue(tag.Value)
	}
	return tags, nil
}

func (p awsProvider) CleanupStorages(storageContainer *types.StorageContainer, retentionDays int) []error {
	log.Debug("[AWS] Cleanup storages")
	s3Clients := p.getCloudS3ClientsByRegion()
	return cleanupStorages(p.cfg, s3Clients, storageContainer, retentionDays)
}

func cleanupStorages(cfg *config.Config, s3Clients map[string]s3Client, storageContainer *types.StorageContainer, retentionDays int) []error {
	retentionTime := time.Now().AddDate(0, 0, -retentionDays)
	storages := storageContainer.Get(types.AWS)
	bucketsByRegion := map[string][]*types.Storage{}
	for _, storage := range storages {
		if cfg.AwsExcludedRegions[strings.ToLower(storage.Region)] {
			log.Infof("[AWS] Skipping S3 region: %s", storage.Region)
			continue
		}
		bucketsByRegion[storage.Region] = append(bucketsByRegion[storage.Region], storage)
	}

	errChan := make(chan error)
	wg := sync.WaitGroup{}
	wg.Add(len(bucketsByRegion))

	for r, b := range bucketsByRegion {
		go func(s3Client s3Client, region string, bucketsInRegion []*types.Storage) {
			defer wg.Done()
			for i := 0; i < len(bucketsInRegion); i += 1 {
				var bucketName = bucketsInRegion[i].Name
				var cleanedUpStorage int64

				listObjectsInput := &s3.ListObjectsV2Input{
					Bucket: &bucketName,
				}
				var objects []*s3.Object
				var listObjectsErr error
				for {
					var listObjectsOutput *s3.ListObjectsV2Output
					listObjectsOutput, listObjectsErr = s3Client.ListObjectsV2(listObjectsInput)
					if listObjectsErr != nil {
						break
					}

					objects = append(objects, listObjectsOutput.Contents...)

					if aws.BoolValue(listObjectsOutput.IsTruncated) && aws.StringValue(listObjectsOutput.NextContinuationToken) != "" {
						listObjectsInput.ContinuationToken = listObjectsOutput.NextContinuationToken
					} else {
						break
					}
				}
				if listObjectsErr != nil {
					log.Errorf("[AWS] Failed to list objects of the bucket %s, skipping its cleanup: %s", bucketName, listObjectsErr)
					errChan <- fmt.Errorf("failed to clean up S3 bucket %s in region %s, its objects could not be listed: %w", bucketName, region, listObjectsErr)
					continue
				}
				for _, object := range objects {
					if object.LastModified.Before(retentionTime) {
						if cfg.DryRun {
							log.Infof("[AWS] Dry-run set, file '%s' in S3 bucket '%s' will not be deleted", *object.Key, bucketName)
						} else {
							log.Infof("[AWS] File '%s' in S3 bucket '%s' will be deleted because it is older than %s.", *object.Key, bucketName, retentionTime)

							deleteObjectInput := &s3.DeleteObjectInput{
								Bucket: &bucketName,
								Key:    object.Key,
							}

							_, deleteObjectErr := s3Client.DeleteObject(deleteObjectInput)

							if deleteObjectErr != nil {
								log.Errorf("[AWS] Failed to delete object '%s' of S3 bucket '%s': %s", aws.StringValue(object.Key), bucketName, deleteObjectErr)
								errChan <- fmt.Errorf("failed to delete object %s of S3 bucket %s in region %s: %w", aws.StringValue(object.Key), bucketName, region, deleteObjectErr)
							} else {
								log.Infof("[AWS] Deleted object: '%s'", *object.Key)
								cleanedUpStorage += *object.Size
							}
						}
					}
				}

				log.Infof("[AWS] Cleaned up %s worth of files in S3 bucket %s", utils.GetHumanReadableFileSize(cleanedUpStorage), bucketName)

				if bucketsInRegion[i].Created.Before(retentionTime) {
					if cfg.DryRun {
						log.Infof("[AWS] Dry-run set, S3 bucket will not be deleted: %s", bucketName)
					} else {
						log.Infof("[AWS] Trying to delete S3 bucket '%s' because it is older than %s.", bucketName, retentionTime)
						deleteInput := &s3.DeleteBucketInput{
							Bucket: &bucketName,
						}

						_, deleteErr := s3Client.DeleteBucket(deleteInput)

						if deleteErr != nil {
							log.Errorf("[AWS] Failed to delete S3 bucket '%s': %s", bucketName, deleteErr)
							errChan <- fmt.Errorf("failed to delete S3 bucket %s in region %s: %w", bucketName, region, deleteErr)
						} else {
							log.Infof("[AWS] S3 bucket deleted successfully: '%s'", bucketName)
						}
					}
				}
			}
		}(s3Clients[r], r, b)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errors []error
	for err := range errChan {
		errors = append(errors, err)
	}

	return errors
}

func (p awsProvider) GetCloudType() types.CloudType {
	if p.govCloud {
		return types.AWS_GOV
	} else {
		return types.AWS
	}
}

type ec2Client interface {
	DescribeRegions(*ec2.DescribeRegionsInput) (*ec2.DescribeRegionsOutput, error)
	DescribeInstances(*ec2.DescribeInstancesInput) (*ec2.DescribeInstancesOutput, error)
	DescribeVolumes(input *ec2.DescribeVolumesInput) (*ec2.DescribeVolumesOutput, error)
	DeleteVolume(input *ec2.DeleteVolumeInput) (*ec2.DeleteVolumeOutput, error)
	DescribeImages(input *ec2.DescribeImagesInput) (*ec2.DescribeImagesOutput, error)
	DeregisterImage(input *ec2.DeregisterImageInput) (*ec2.DeregisterImageOutput, error)
	DetachVolume(input *ec2.DetachVolumeInput) (*ec2.VolumeAttachment, error)
	DescribeVpcs(input *ec2.DescribeVpcsInput) (*ec2.DescribeVpcsOutput, error)
	DescribeVpcEndpoints(input *ec2.DescribeVpcEndpointsInput) (*ec2.DescribeVpcEndpointsOutput, error)
	DescribeVpcEndpointServiceConfigurations(input *ec2.DescribeVpcEndpointServiceConfigurationsInput) (*ec2.DescribeVpcEndpointServiceConfigurationsOutput, error)
	DeleteVpcEndpoints(input *ec2.DeleteVpcEndpointsInput) (*ec2.DeleteVpcEndpointsOutput, error)
	DeleteVpcEndpointServiceConfigurations(input *ec2.DeleteVpcEndpointServiceConfigurationsInput) (*ec2.DeleteVpcEndpointServiceConfigurationsOutput, error)
	DeleteVpc(input *ec2.DeleteVpcInput) (*ec2.DeleteVpcOutput, error)
	DescribeSubnets(input *ec2.DescribeSubnetsInput) (*ec2.DescribeSubnetsOutput, error)
	DeleteSubnet(input *ec2.DeleteSubnetInput) (*ec2.DeleteSubnetOutput, error)
	DescribeInternetGateways(input *ec2.DescribeInternetGatewaysInput) (*ec2.DescribeInternetGatewaysOutput, error)
	DescribeEgressOnlyInternetGateways(input *ec2.DescribeEgressOnlyInternetGatewaysInput) (*ec2.DescribeEgressOnlyInternetGatewaysOutput, error)
	DescribeNatGateways(input *ec2.DescribeNatGatewaysInput) (*ec2.DescribeNatGatewaysOutput, error)
	DescribeNetworkInterfaces(input *ec2.DescribeNetworkInterfacesInput) (*ec2.DescribeNetworkInterfacesOutput, error)
	DetachInternetGateway(input *ec2.DetachInternetGatewayInput) (*ec2.DetachInternetGatewayOutput, error)
	DetachNetworkInterface(input *ec2.DetachNetworkInterfaceInput) (*ec2.DetachNetworkInterfaceOutput, error)
	DeleteInternetGateway(input *ec2.DeleteInternetGatewayInput) (*ec2.DeleteInternetGatewayOutput, error)
	DeleteEgressOnlyInternetGateway(input *ec2.DeleteEgressOnlyInternetGatewayInput) (*ec2.DeleteEgressOnlyInternetGatewayOutput, error)
	DescribeRouteTables(input *ec2.DescribeRouteTablesInput) (*ec2.DescribeRouteTablesOutput, error)
	DeleteRouteTable(input *ec2.DeleteRouteTableInput) (*ec2.DeleteRouteTableOutput, error)
	DeleteNatGateway(input *ec2.DeleteNatGatewayInput) (*ec2.DeleteNatGatewayOutput, error)
	DescribeNetworkAcls(input *ec2.DescribeNetworkAclsInput) (*ec2.DescribeNetworkAclsOutput, error)
	DeleteNetworkAcl(input *ec2.DeleteNetworkAclInput) (*ec2.DeleteNetworkAclOutput, error)
	DeleteNetworkInterface(input *ec2.DeleteNetworkInterfaceInput) (*ec2.DeleteNetworkInterfaceOutput, error)
	DescribeSecurityGroups(input *ec2.DescribeSecurityGroupsInput) (*ec2.DescribeSecurityGroupsOutput, error)
	DeleteSecurityGroup(input *ec2.DeleteSecurityGroupInput) (*ec2.DeleteSecurityGroupOutput, error)
	DisassociateRouteTable(input *ec2.DisassociateRouteTableInput) (*ec2.DisassociateRouteTableOutput, error)
	TerminateInstances(input *ec2.TerminateInstancesInput) (*ec2.TerminateInstancesOutput, error)
	StopInstances(input *ec2.StopInstancesInput) (*ec2.StopInstancesOutput, error)
	WaitUntilInstanceTerminated(input *ec2.DescribeInstancesInput) error
	DescribeAddresses(input *ec2.DescribeAddressesInput) (*ec2.DescribeAddressesOutput, error)
	ReleaseAddress(input *ec2.ReleaseAddressInput) (*ec2.ReleaseAddressOutput, error)
	RevokeSecurityGroupIngress(input *ec2.RevokeSecurityGroupIngressInput) (*ec2.RevokeSecurityGroupIngressOutput, error)
	RevokeSecurityGroupEgress(input *ec2.RevokeSecurityGroupEgressInput) (*ec2.RevokeSecurityGroupEgressOutput, error)
}

type cfClient interface {
	DescribeStacks(*cloudformation.DescribeStacksInput) (*cloudformation.DescribeStacksOutput, error)
	ListStackResources(*cloudformation.ListStackResourcesInput) (*cloudformation.ListStackResourcesOutput, error)
	DeleteStack(input *cloudformation.DeleteStackInput) (*cloudformation.DeleteStackOutput, error)
	DescribeStackResource(input *cloudformation.DescribeStackResourceInput) (*cloudformation.DescribeStackResourceOutput, error)
	DescribeStackResources(input *cloudformation.DescribeStackResourcesInput) (*cloudformation.DescribeStackResourcesOutput, error)
	WaitUntilStackDeleteComplete(input *cloudformation.DescribeStacksInput) error
}

type cloudTrailClient interface {
	LookupEvents(input *cloudtrail.LookupEventsInput) (*cloudtrail.LookupEventsOutput, error)
}

type iamClient interface {
	ListUsers(*iam.ListUsersInput) (*iam.ListUsersOutput, error)
	ListAccessKeys(*iam.ListAccessKeysInput) (*iam.ListAccessKeysOutput, error)
}

type rdsClient interface {
	DescribeDBInstances(input *rds.DescribeDBInstancesInput) (*rds.DescribeDBInstancesOutput, error)
	ListTagsForResource(input *rds.ListTagsForResourceInput) (*rds.ListTagsForResourceOutput, error)
	ModifyDBInstance(input *rds.ModifyDBInstanceInput) (*rds.ModifyDBInstanceOutput, error)
	StopDBInstance(input *rds.StopDBInstanceInput) (*rds.StopDBInstanceOutput, error)
}

type autoScalingClient interface {
	DescribeAutoScalingInstances(input *autoscaling.DescribeAutoScalingInstancesInput) (*autoscaling.DescribeAutoScalingInstancesOutput, error)
	SuspendProcesses(input *autoscaling.ScalingProcessQuery) (*autoscaling.SuspendProcessesOutput, error)
}

type elbClient interface {
	DescribeLoadBalancers(input *elb.DescribeLoadBalancersInput) (*elb.DescribeLoadBalancersOutput, error)
	DescribeTags(input *elb.DescribeTagsInput) (*elb.DescribeTagsOutput, error)
	DescribeTargetGroups(input *elb.DescribeTargetGroupsInput) (*elb.DescribeTargetGroupsOutput, error)
	DescribeTargetHealth(input *elb.DescribeTargetHealthInput) (*elb.DescribeTargetHealthOutput, error)
	DeleteLoadBalancer(input *elb.DeleteLoadBalancerInput) (*elb.DeleteLoadBalancerOutput, error)
	ModifyLoadBalancerAttributes(input *elb.ModifyLoadBalancerAttributesInput) (*elb.ModifyLoadBalancerAttributesOutput, error)
	DeleteTargetGroup(input *elb.DeleteTargetGroupInput) (*elb.DeleteTargetGroupOutput, error)
}

type cloudWatchClient interface {
	DescribeAlarms(input *cloudwatch.DescribeAlarmsInput) (*cloudwatch.DescribeAlarmsOutput, error)
	DeleteAlarms(input *cloudwatch.DeleteAlarmsInput) (*cloudwatch.DeleteAlarmsOutput, error)
}

type s3Client interface {
	DeleteBucket(input *s3.DeleteBucketInput) (*s3.DeleteBucketOutput, error)
	ListBuckets(input *s3.ListBucketsInput) (*s3.ListBucketsOutput, error)
	GetBucketTagging(input *s3.GetBucketTaggingInput) (*s3.GetBucketTaggingOutput, error)
	GetBucketLocation(input *s3.GetBucketLocationInput) (*s3.GetBucketLocationOutput, error)
	ListObjectsV2(input *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error)
	DeleteObject(input *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error)
}

func getInstances(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client, cloudTrailClients map[string]cloudTrailClient) ([]*types.Instance, error) {
	instChan := make(chan *types.Instance, 5)
	wg := sync.WaitGroup{}
	wg.Add(len(ec2Clients))

	for r, c := range ec2Clients {
		log.Debugf("[AWS] Fetching instances from: %s", r)
		go func(region string, ec2Client ec2Client, cloudTrailClient cloudTrailClient) {
			defer wg.Done()

			request := &ec2.DescribeInstancesInput{}
			for {
				instanceResult, e := ec2Client.DescribeInstances(request)
				if e != nil {
					log.Errorf("[AWS] Failed to fetch the instances in region: %s, err: %s", region, e)
					return
				}
				log.Debugf("[AWS] Processing instances (%d): [%s] in region: %s", len(instanceResult.Reservations), instanceResult.Reservations, region)
				for _, res := range instanceResult.Reservations {
					for _, inst := range res.Instances {
						i := newInstance(cfg, cloudType, inst)
						if len(i.Owner) == 0 && i.State == types.Running {
							log.Debugf("[AWS] instance %s does not have an %s tag, check CloudTrail logs", i.Name, cfg.OwnerLabel)
							if iamUser := getIAMUserFromCloudTrail(*inst.InstanceId, cloudTrailClient); iamUser != nil {
								i.Metadata = map[string]string{"IAMUser": *iamUser}
							}
						}
						instChan <- i
					}
				}
				if token := aws.StringValue(instanceResult.NextToken); token != "" {
					request.SetNextToken(token)
				} else {
					break
				}
			}

		}(r, c, cloudTrailClients[r])
	}

	go func() {
		wg.Wait()
		close(instChan)
	}()

	var instances []*types.Instance
	for inst := range instChan {
		instances = append(instances, inst)
	}
	return instances, nil
}

// getCFStacks returns the stacks of successful regions, the regions whose listing failed and their errors.
func getCFStacks(cfg *config.Config, cloudType types.CloudType, cfClients map[string]cfClient) ([]*types.Stack, map[string]bool, error) {
	cfChan := make(chan *types.Stack, 5)
	errChan := make(chan regionError, len(cfClients))
	wg := sync.WaitGroup{}
	wg.Add(len(cfClients))

	for r, c := range cfClients {
		log.Debugf("[AWS] Fetching CloudFormation from: %s", r)
		go func(region string, cfClient cfClient) {
			defer wg.Done()
			nextToken := ""

			for {
				request := &cloudformation.DescribeStacksInput{}
				if nextToken != "" {
					request.SetNextToken(nextToken)
				}
				stackResult, e := cfClient.DescribeStacks(request)
				if e != nil {
					log.Errorf("[AWS] Failed to fetch the CloudFormation stacks in region: %s, err: %s", region, e)
					errChan <- regionError{region, e}
					return
				}
				log.Debugf("[AWS] Processing stacks (%d) in region: %s: [%s]", len(stackResult.Stacks), region, stackResult.Stacks)
				for _, s := range stackResult.Stacks {
					stack := newStack(cfg, cloudType, s, region)
					cfChan <- stack
				}
				if token := aws.StringValue(stackResult.NextToken); token != "" {
					nextToken = token
				} else {
					break
				}
			}
		}(r, c)
	}

	go func() {
		wg.Wait()
		close(cfChan)
		close(errChan)
	}()

	var stacks []*types.Stack
	for stack := range cfChan {
		stacks = append(stacks, stack)
	}
	var errs []error
	failedRegions := map[string]bool{}
	for re := range errChan {
		failedRegions[re.region] = true
		errs = append(errs, re.err)
	}
	sort.Slice(stacks, func(p, q int) bool {
		return stacks[p].Created.After(stacks[q].Created)
	})
	return stacks, failedRegions, regionErrors(errs, len(failedRegions), len(cfClients))
}

type AwsNativeStack struct {
	Type           string
	ID             string
	Region         string
	LoadBalancers  []string
	Instances      []string
	Volumes        []string
	SecurityGroups []string
	ElasticIps     []string
	Alarms         []string
	Created        time.Time
	Owner          string
	State          types.State
	Tags           types.Tags
}

func getNativeStacks(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client, elbClients map[string]elbClient, cloudWatchClients map[string]cloudWatchClient, cfStacks []*types.Stack, cfClients map[string]cfClient, failedCFRegions map[string]bool) ([]*types.Stack, error) {
	stackChan := make(chan AwsNativeStack, 5)
	errChan := make(chan regionError, len(ec2Clients)) // One failure at most per region.
	wg := sync.WaitGroup{}
	wg.Add(len(ec2Clients))

	for r, c := range ec2Clients {
		log.Debugf("[AWS] Fetching resources and assembling native stacks from region: %s", r)
		go func(region string, ec2Client ec2Client, elbClient elbClient, cloudWatchClient cloudWatchClient) {
			defer wg.Done()
			// Without the full CF inventory, CF ownership is unknown and orphan LB detection is unsafe.
			// The CF error is already reported, so the region is just skipped.
			if failedCFRegions[region] {
				log.Warnf("[AWS] Skipping native stack assembly in region %s, as its CloudFormation stacks could not be listed", region)
				return
			}

			elbRequest := &elb.DescribeLoadBalancersInput{}
			loadBalancersByGroup := map[string][]*elb.LoadBalancer{}
			loadBalancerTags := map[string]types.Tags{}
			inventory := &orphanLBInventory{region: region, cfClient: cfClients[region], ec2Client: ec2Client, elbClient: elbClient, stacks: cfStacks}
			for {
				loadBalancersOutput, err := elbClient.DescribeLoadBalancers(elbRequest)
				if err != nil {
					log.Errorf("[AWS] Failed to fetch load balancers in region %s, err: %s", region, err)
					errChan <- regionError{region, err}
					return
				}
				for _, loadBalancer := range loadBalancersOutput.LoadBalancers {
					tagsResponse, err := elbClient.DescribeTags(&elb.DescribeTagsInput{ResourceArns: []*string{loadBalancer.LoadBalancerArn}})
					if err != nil {
						if isMissingOrphanResource(err) {
							log.Warnf("[AWS] Load balancer %s disappeared during discovery in %s", aws.StringValue(loadBalancer.LoadBalancerName), region)
							continue
						}
						// Tags assign LBs to Native stacks, so incomplete reads are
						// core inventory failures, not optional orphan-check failures.
						log.Errorf("[AWS] Failed to fetch tags of load balancer %s in region %s: %s", aws.StringValue(loadBalancer.LoadBalancerName), region, err)
						errChan <- regionError{region, err}
						return
					}
					for _, tagDescription := range tagsResponse.TagDescriptions {
						tags := getElbTags(tagDescription.Tags)
						loadBalancerTags[aws.StringValue(loadBalancer.LoadBalancerArn)] = tags
						if group := tags[cfg.ResourceGroupingLabel]; group != "" {
							loadBalancersByGroup[group] = append(loadBalancersByGroup[group], loadBalancer)
						}
					}
				}
				if token := aws.StringValue(loadBalancersOutput.NextMarker); token != "" {
					elbRequest.SetMarker(token)
				} else {
					break
				}
			}

			elasticIpsByGroup := map[string][]*ec2.Address{}
			elasticIpsOutput, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{})
			if err != nil {
				log.Errorf("[AWS] Failed to fetch elastic IPs in region %s, err: %s", region, err)
				errChan <- regionError{region, err}
				return
			}
			for _, ip := range elasticIpsOutput.Addresses {
				tags := getEc2Tags(ip.Tags)
				if _, ok := tags[CF_TAG]; ok {
					log.Debugf("[AWS] Skipping elastic IP %s in region %s for native stack assembly, as it has a CF tag", *ip.PublicIp, region)
					continue
				}
				if group, ok := tags[cfg.ResourceGroupingLabel]; ok {
					elasticIpsByGroup[group] = append(elasticIpsByGroup[group], ip)
				}
			}

			securityGroupsRequest := &ec2.DescribeSecurityGroupsInput{}
			securityGroupsByGroup := map[string][]*ec2.SecurityGroup{}
			for {
				securityGroupsOutput, err := ec2Client.DescribeSecurityGroups(securityGroupsRequest)
				if err != nil {
					log.Errorf("[AWS] Failed to fetch security groups in region %s, err: %s", region, err)
					errChan <- regionError{region, err}
					return
				}
				for _, sg := range securityGroupsOutput.SecurityGroups {
					tags := getEc2Tags(sg.Tags)
					if _, ok := tags[CF_TAG]; ok {
						log.Debugf("[AWS] Skipping security group %s in region %s for native stack assembly, as it has a CF tag", *sg.GroupName, region)
						continue
					}
					if group, ok := tags[cfg.ResourceGroupingLabel]; ok {
						securityGroupsByGroup[group] = append(securityGroupsByGroup[group], sg)
					}
				}
				if token := aws.StringValue(securityGroupsOutput.NextToken); token != "" {
					securityGroupsRequest.SetNextToken(token)
				} else {
					break
				}
			}

			alarmsByInstanceId := map[string]*cloudwatch.MetricAlarm{}
			alarmRequest := &cloudwatch.DescribeAlarmsInput{}
			for {
				output, err := cloudWatchClient.DescribeAlarms(alarmRequest)
				if err != nil {
					log.Errorf("[AWS] Failed to fetch the CloudWatch alarms in region: %s, err: %s", region, err)
					errChan <- regionError{region, err}
					return
				}
				for _, alarm := range output.MetricAlarms {
					for _, d := range alarm.Dimensions {
						if *d.Name == "InstanceId" {
							alarmsByInstanceId[*d.Value] = alarm
						}
					}
				}
				if token := aws.StringValue(output.NextToken); token != "" {
					alarmRequest.SetNextToken(token)
				} else {
					break
				}
			}

			ec2Request := &ec2.DescribeInstancesInput{}
			awsInstances := []*ec2.Instance{}
			for {
				instancesOutput, err := ec2Client.DescribeInstances(ec2Request)
				if err != nil {
					log.Errorf("[AWS] Failed to fetch the instances in region: %s, err: %s", region, err)
					errChan <- regionError{region, err}
					return
				}
				for _, r := range instancesOutput.Reservations {
					awsInstances = append(awsInstances, r.Instances...)
				}
				if token := aws.StringValue(instancesOutput.NextToken); token != "" {
					ec2Request.SetNextToken(token)
				} else {
					break
				}
			}

			groupsWithCompute := map[string]bool{}
			for _, i := range awsInstances {
				if !isTerminatedInstance(i) {
					groupsWithCompute[getEc2Tags(i.Tags)[cfg.ResourceGroupingLabel]] = true
				}
			}
			nativeStacks := map[string]*AwsNativeStack{}
			var orphanStacks []*AwsNativeStack
			for _, awsInstance := range awsInstances {
				instance := newInstance(cfg, cloudType, awsInstance)
				if _, ok := instance.Tags[CF_TAG]; ok {
					log.Debugf("[AWS] Skipping instance %s in region %s for native stack assembly, as it has a CF tag", instance.ID, region)
					continue
				}
				group, ok := instance.Tags[cfg.ResourceGroupingLabel]
				if !ok {
					log.Debugf("[AWS] Failed to find stack for instance %s with grouping tag %s in region %s", instance.ID, cfg.ResourceGroupingLabel, region)
					continue
				}

				if _, ok := nativeStacks[group]; !ok {
					log.Debugf("[AWS] Creating stack for instance %s", instance.ID)
					newStack := &AwsNativeStack{
						Type:           TYPE_NATIVE,
						ID:             group,
						Region:         region,
						LoadBalancers:  []string{},
						Instances:      []string{},
						SecurityGroups: []string{},
						ElasticIps:     []string{},
						Alarms:         []string{},
						Created:        instance.Created,
						Owner:          instance.Owner,
						State:          instance.State,
						Tags:           instance.Tags,
					}

					// Keep terminated-only groups' LBs for separate reconciliation;
					// preserve their existing native metadata/state and other resources.
					if loadBalancers, ok := loadBalancersByGroup[group]; ok && groupsWithCompute[group] {
						for _, loadBalancer := range loadBalancers {
							newStack.LoadBalancers = append(newStack.LoadBalancers, *loadBalancer.LoadBalancerArn)
						}
						delete(loadBalancersByGroup, group)
					}
					if elasticIps, ok := elasticIpsByGroup[group]; ok {
						for _, ip := range elasticIps {
							newStack.ElasticIps = append(newStack.ElasticIps, *ip.AllocationId)
						}
						delete(elasticIpsByGroup, group)
					}
					if securityGroups, ok := securityGroupsByGroup[group]; ok {
						for _, securityGroup := range securityGroups {
							newStack.SecurityGroups = append(newStack.SecurityGroups, *securityGroup.GroupId)
						}
						delete(securityGroupsByGroup, group)
					}

					nativeStacks[group] = newStack
				}
				nativeStack := nativeStacks[group]
				nativeStack.Instances = append(nativeStack.Instances, instance.ID)

				if alarm, ok := alarmsByInstanceId[instance.ID]; ok {
					nativeStack.Alarms = append(nativeStack.Alarms, *alarm.AlarmName)
				}

				for key, value := range instance.Tags {
					nativeStack.Tags[key] = value
				}

				if instance.State != nativeStack.State {
					if instance.State == types.Running && nativeStack.State == types.Stopped {
						nativeStack.State = types.Running
					} else if instance.State == types.Stopped && nativeStack.State == types.Running {
						nativeStack.State = types.Running
					} else {
						nativeStack.State = types.Unknown
					}
				}

				if instance.Created.Before(nativeStack.Created) {
					nativeStack.Created = instance.Created
				}

				for _, blockDeviceMapping := range awsInstance.BlockDeviceMappings {
					if !*blockDeviceMapping.Ebs.DeleteOnTermination {
						nativeStack.Volumes = append(nativeStack.Volumes, *blockDeviceMapping.Ebs.VolumeId)
					}
				}
			}

			cfStackGroups := []string{}
			for _, cfStack := range cfStacks {
				if group, ok := cfStack.Tags[cfg.ResourceGroupingLabel]; ok {
					cfStackGroups = append(cfStackGroups, group)
				}
			}
			log.Debugf("[AWS] CF stack groups in region %s: %s", region, strings.Join(cfStackGroups, ","))

			for group, lbs := range loadBalancersByGroup {
				native := nativeStacks[group]
				if native != nil && native.State != types.Terminated {
					// LBs of existing native stacks retain legacy Native cleanup.
					for _, lb := range lbs {
						native.LoadBalancers = append(native.LoadBalancers, aws.StringValue(lb.LoadBalancerArn))
					}
					delete(loadBalancersByGroup, group)
					continue
				}
				// Terminated stacks still go through assembly: terminated instance records linger for ~1h,
				// and longrunning filters out Terminated stacks, so their LBs would otherwise never be cleaned.
				orphan, err := assembleOrphanLoadBalancerStack(cfg, group, lbs, loadBalancerTags, awsInstances, inventory)
				if err != nil {
					log.Warnf("[AWS] Skipping unverifiable orphan LB group %s in region %s: %s", group, region, err)
				}
				if orphan != nil {
					orphanStacks = append(orphanStacks, orphan)
					delete(loadBalancersByGroup, group)
				} else if native != nil {
					// Rejected or unverifiable candidates retain legacy Native cleanup.
					for _, lb := range lbs {
						native.LoadBalancers = append(native.LoadBalancers, aws.StringValue(lb.LoadBalancerArn))
					}
					delete(loadBalancersByGroup, group)
				}
			}

			if len(loadBalancersByGroup) != 0 {
				for group, loadBalancers := range loadBalancersByGroup {
					if !utils.IsAnyEquals(group, cfStackGroups...) {
						lbNames := []string{}
						for _, lb := range loadBalancers {
							lbNames = append(lbNames, *lb.LoadBalancerName)
						}
						log.Debugf("[AWS] Loadbalancers %s with group %s does not have a stack in region %s", strings.Join(lbNames, ","), group, region)
					}
				}
			}

			if len(elasticIpsByGroup) != 0 {
				for group, ips := range elasticIpsByGroup {
					if !utils.IsAnyEquals(group, cfStackGroups...) {
						ipAddresses := []string{}
						for _, ip := range ips {
							ipAddresses = append(ipAddresses, *ip.PublicIp)
						}
						log.Debugf("[AWS] Elastic IPs %s with group %s does not have a stack in region %s", strings.Join(ipAddresses, ","), group, region)
					}
				}
			}

			if len(securityGroupsByGroup) != 0 {
				for group, securityGroups := range securityGroupsByGroup {
					if !utils.IsAnyEquals(group, cfStackGroups...) {
						securityGroupIds := []string{}
						for _, sg := range securityGroups {
							securityGroupIds = append(securityGroupIds, *sg.GroupId)
						}
						log.Debugf("[AWS] Security groups %s with group %s does not have a stack in region %s", strings.Join(securityGroupIds, ","), group, region)
					}
				}
			}

			for _, nativeStack := range nativeStacks {
				stackChan <- *nativeStack
			}
			for _, orphan := range orphanStacks {
				stackChan <- *orphan
			}
		}(r, c, elbClients[r], cloudWatchClients[r])
	}

	go func() {
		wg.Wait()
		close(stackChan)
		close(errChan)
	}()

	var stacks []*types.Stack
	for awsStack := range stackChan {
		stacks = append(stacks, &types.Stack{
			ID:        awsStack.ID,
			Name:      awsStack.ID,
			Created:   awsStack.Created,
			CloudType: cloudType,
			Tags:      awsStack.Tags,
			Owner:     awsStack.Owner,
			Region:    awsStack.Region,
			State:     awsStack.State,
			Metadata: map[string]string{
				METADATA_TYPE:            awsStack.Type,
				METADATA_LOAD_BALANCERS:  strings.Join(awsStack.LoadBalancers, ","),
				METADATA_INSTANCES:       strings.Join(awsStack.Instances, ","),
				METADATA_VOLUMES:         strings.Join(awsStack.Volumes, ","),
				METADATA_SECURITY_GROUPS: strings.Join(awsStack.SecurityGroups, ","),
				METADATA_ELASTIC_IPS:     strings.Join(awsStack.ElasticIps, ","),
				METADATA_ALARMS:          strings.Join(awsStack.Alarms, ","),
			},
		})
	}
	var errs []error
	failedRegions := map[string]bool{}
	for re := range errChan {
		failedRegions[re.region] = true
		errs = append(errs, re.err)
	}
	// A region skipped because of its CloudFormation error is not listed completely either; that error is reported by getCFStacks.
	for region := range ec2Clients {
		if failedCFRegions[region] {
			failedRegions[region] = true
		}
	}
	return stacks, regionErrors(errs, len(failedRegions), len(ec2Clients))
}

func getImages(cloudType types.CloudType, ec2Clients map[string]ec2Client) ([]*types.Image, error) {
	imgChan := make(chan *types.Image)
	wg := sync.WaitGroup{}
	wg.Add(len(ec2Clients))

	for r, c := range ec2Clients {
		log.Debugf("[AWS] Fetching images from region: %s", r)
		go func(region string, ec2Client ec2Client) {
			defer wg.Done()

			result, err := ec2Client.DescribeImages(&ec2.DescribeImagesInput{Owners: []*string{&(&types.S{S: "self"}).S}})
			if err != nil {
				log.Errorf("[AWS] Failed to fetch the images in region: %s, err: %s", region, err)
				return
			}
			log.Debugf("[AWS] Processing images (%d): [%s] in region: %s", len(result.Images), result.Images, region)
			for _, img := range result.Images {
				imgChan <- newImage(cloudType, img, region)
			}

		}(r, c)
	}

	go func() {
		wg.Wait()
		close(imgChan)
	}()

	var images []*types.Image
	for img := range imgChan {
		images = append(images, img)
	}

	return images, nil
}

func getDisk(cfg *config.Config, cloudType types.CloudType, ec2Client ec2Client, volumeId string) (*types.Disk, error) {
	result, err := ec2Client.DescribeVolumes(&ec2.DescribeVolumesInput{VolumeIds: []*string{&volumeId}})
	if err != nil {
		log.Errorf("[AWS] Failed to fetch the volume, err: %s", err)
		return nil, err
	}
	log.Debugf("[AWS] Processing volumes (%d): [%s]", len(result.Volumes), result.Volumes)

	if len(result.Volumes) == 0 {
		return nil, errors.New(fmt.Sprintf("Volume not found with id '%s'", volumeId))
	}
	return newDisk(cfg, cloudType, result.Volumes[0]), nil

}

func getDisks(cfg *config.Config, cloudType types.CloudType, ec2Clients map[string]ec2Client) ([]*types.Disk, error) {
	diskChan := make(chan *types.Disk)
	wg := sync.WaitGroup{}
	wg.Add(len(ec2Clients))

	for r, c := range ec2Clients {
		log.Debugf("[AWS] Fetching volumes from region: %s", r)
		go func(region string, ec2Client ec2Client) {
			defer wg.Done()

			result, err := ec2Client.DescribeVolumes(&ec2.DescribeVolumesInput{})
			if err != nil {
				log.Errorf("[AWS] Failed to fetch the volumes in region: %s, err: %s", region, err)
				return
			}
			log.Debugf("[AWS] Processing volumes (%d): [%s] in region: %s", len(result.Volumes), result.Volumes, region)
			for _, vol := range result.Volumes {
				diskChan <- newDisk(cfg, cloudType, vol)
			}

		}(r, c)
	}

	go func() {
		wg.Wait()
		close(diskChan)
	}()

	var disks []*types.Disk
	for d := range diskChan {
		disks = append(disks, d)
	}

	return disks, nil
}

type cloudTrailEvent struct {
	UserIdentity struct {
		T string `json:"type"`
	} `json:"userIdentity"`
}

func getIAMUserFromCloudTrail(resourceID string, cloudTrailClient cloudTrailClient) *string {
	attributes := []*cloudtrail.LookupAttribute{{
		AttributeKey:   &(&types.S{S: "ResourceName"}).S,
		AttributeValue: &(&types.S{S: resourceID}).S,
	}}
	events, err := cloudTrailClient.LookupEvents(&cloudtrail.LookupEventsInput{LookupAttributes: attributes})
	if err != nil {
		log.Errorf("[AWS] Failed to retrieve CloudTrail events for resource %s, err: %s", resourceID, err.Error())
		return nil
	}
	for _, event := range events.Events {
		var eventSource cloudTrailEvent
		if err := json.Unmarshal([]byte(*event.CloudTrailEvent), &eventSource); err != nil {
			log.Errorf("[AWS] Failed to unmarshal the CloudTrail event source, err: %s", err.Error())
			return nil
		}
		idType := eventSource.UserIdentity.T
		if idType == "IAMUser" || idType == "AssumedRole" {
			return event.Username
		}
	}
	return nil
}

func getAccesses(cloudType types.CloudType, iamClient iamClient) ([]*types.Access, error) {
	users, err := iamClient.ListUsers(&iam.ListUsersInput{MaxItems: &(&types.I64{I: 1000}).I})
	if err != nil {
		return nil, err
	}
	log.Debugf("[AWS] Processing users (%d): %s", len(users.Users), users.Users)
	var accesses []*types.Access
	for _, u := range users.Users {
		log.Debugf("[AWS] Fetching access keys for: %s", *u.UserName)
		req := &iam.ListAccessKeysInput{
			UserName: u.UserName,
			MaxItems: &(&types.I64{I: 1000}).I,
		}
		resp, err := iamClient.ListAccessKeys(req)
		if err != nil {
			return nil, err
		}
		log.Debugf("[AWS] Processing access keys (%d): [%s]", len(resp.AccessKeyMetadata), resp.AccessKeyMetadata)
		for _, akm := range resp.AccessKeyMetadata {
			accessKey := *akm.AccessKeyId
			name := accessKey[0:10] + "..."
			if *akm.Status != "Active" {
				log.Debugf("[AWS] Access key is not active: %s", name)
				continue
			}
			accesses = append(accesses, &types.Access{
				CloudType: cloudType,
				Name:      name,
				Owner:     *akm.UserName,
				Created:   getCreated(akm.CreateDate),
				Tags:      types.Tags{},
			})
		}
	}
	return accesses, nil
}

func getAlerts(cloudType types.CloudType, cloudWatchClients map[string]cloudWatchClient, ec2Clients map[string]ec2Client) ([]*types.Alert, error) {
	alertChan := make(chan *types.Alert)
	wg := sync.WaitGroup{}
	wg.Add(len(cloudWatchClients))

	for r, c := range cloudWatchClients {
		go func(region string, cloudWatchClient cloudWatchClient, ec2Client ec2Client) {
			defer wg.Done()

			input := &cloudwatch.DescribeAlarmsInput{}
			for {
				log.Debugf("[AWS] Fetching CloudWatch alerts from: %s", region)
				output, err := cloudWatchClient.DescribeAlarms(input)
				if err != nil {
					log.Errorf("[AWS] Failed to fetch the CloudWatch alarms in region: %s, err: %s", region, err)
					return
				}
				for _, a := range output.MetricAlarms {
					alert := types.Alert{
						ID:        *a.AlarmArn,
						Name:      *a.AlarmName,
						Created:   *a.AlarmConfigurationUpdatedTimestamp,
						CloudType: cloudType,
						Owner:     "",
						Region:    region,
						State:     getAlarmState(*a),
						Tags:      map[string]string{},
						Metadata:  map[string]string{},
					}
					for _, d := range a.Dimensions {
						alert.Metadata[*d.Name] = *d.Value
					}
					if instanceId, ok := alert.Metadata["InstanceId"]; ok && alert.State == types.Unused {
						// AWS reports alarms of stopped instances the same as of terminated instances, so their instances have to be queried
						log.Debugf("[AWS] Querying instance %s for alert %s", instanceId, alert.ID)
						request := &ec2.DescribeInstancesInput{
							InstanceIds: aws.StringSlice([]string{instanceId}),
						}
						_, err := ec2Client.DescribeInstances(request)
						if err != nil {
							if awsErr, ok := err.(awserr.Error); ok {
								if awsErr.Code() != ec2.UnsuccessfulInstanceCreditSpecificationErrorCodeInvalidInstanceIdNotFound {
									log.Warnf("[AWS] Error received when querying instance %s, err: %s", instanceId, err)
									alert.State = types.Unknown
								}
							} else {
								log.Warnf("[AWS] Error received when querying instance %s, err: %s", instanceId, err)
								alert.State = types.Unknown
							}
						} else {
							alert.State = types.InUse
						}
					}
					alertChan <- &alert
				}
				if token := aws.StringValue(output.NextToken); token != "" {
					input.SetNextToken(token)
				} else {
					break
				}
			}
		}(r, c, ec2Clients[r])
	}

	go func() {
		wg.Wait()
		close(alertChan)
	}()

	var alerts []*types.Alert
	for alert := range alertChan {
		alerts = append(alerts, alert)
	}
	return alerts, nil
}

func deleteAlerts(cfg *config.Config, cloudWatchClients map[string]cloudWatchClient, alerts []*types.Alert) []error {
	log.Infof("[AWS] Deleting %d alerts", len(alerts))

	regionAlerts := map[string][]*types.Alert{}
	for _, alert := range alerts {
		regionAlerts[alert.Region] = append(regionAlerts[alert.Region], alert)
	}

	errChan := make(chan error)
	wg := sync.WaitGroup{}
	wg.Add(len(regionAlerts))

	for r, a := range regionAlerts {
		go func(cloudWatchClient cloudWatchClient, region string, alertsInRegion []*types.Alert) {
			defer wg.Done()

			alertNames := []string{}
			for _, alert := range alerts {
				alertNames = append(alertNames, alert.Name)
			}

			for i := 0; i < len(alertsInRegion); i += awsBulkOperationSize {
				endIndex := i + awsBulkOperationSize
				if endIndex > len(alertsInRegion) {
					endIndex = len(alertsInRegion)
				}
				currentAlertNames := alertNames[i:endIndex]
				if cfg.DryRun {
					log.Infof("[AWS] Dry-run set, alerts %s were not deleted in region %s", currentAlertNames, region)
				} else {
					log.Infof("[AWS] Deleting alerts %s in region %s", currentAlertNames, region)
					_, err := cloudWatchClient.DeleteAlarms(&cloudwatch.DeleteAlarmsInput{
						AlarmNames: aws.StringSlice(currentAlertNames),
					})
					if err != nil {
						log.Errorf("[AWS] Failed to delete alerts %s in region %s, err: %s", currentAlertNames, region, err)
						errChan <- err
					}
				}
			}
		}(cloudWatchClients[r], r, a)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var errors []error
	for err := range errChan {
		errors = append(errors, err)
	}

	return errors
}

func getDatabases(cfg *config.Config, cloudType types.CloudType, rdsClients map[string]rdsClient, cloudTrailClients map[string]cloudTrailClient) ([]*types.Database, error) {
	dbChan := make(chan *types.Database)
	wg := sync.WaitGroup{}
	wg.Add(len(rdsClients))

	for r, c := range rdsClients {
		log.Debugf("[AWS] Fetching RDS instances from: %s", r)
		go func(region string, rdsClient rdsClient, cloudTrailClient cloudTrailClient) {
			defer wg.Done()

			result, err := rdsClient.DescribeDBInstances(&rds.DescribeDBInstancesInput{})
			if err != nil {
				log.Errorf("[AWS] Failed to fetch the RDS instances in region: %s, err: %s", region, err)
				return
			}
			databases := result.DBInstances
			log.Debugf("[AWS] Processing databases (%d): %s", len(databases), databases)
			for _, db := range databases {
				tags, err := rdsClient.ListTagsForResource(&rds.ListTagsForResourceInput{
					ResourceName: db.DBInstanceArn,
				})
				if err != nil {
					// without its tags the ignore and owner labels of the database are unknown, so it must not be acted on
					log.Errorf("[AWS] Failed to list the tags of database %s in region %s, it is skipped, err: %s", aws.StringValue(db.DBInstanceIdentifier), region, err)
					continue
				}
				d := newDatabase(cfg, cloudType, *db, tags)
				if d.State == types.Running && len(d.Owner) == 0 {
					log.Debugf("[AWS] Check CloudTrail for database: %s", d.Name)
					if iamUser := getIAMUserFromCloudTrail(d.Name, cloudTrailClient); iamUser != nil {
						d.Metadata = map[string]string{"IAMUser": *iamUser}
					}
				}
				dbChan <- d
			}

		}(r, c, cloudTrailClients[r])
	}

	go func() {
		wg.Wait()
		close(dbChan)
	}()

	var databases []*types.Database
	for db := range dbChan {
		databases = append(databases, db)
	}
	return databases, nil
}

func getRegions(cfg *config.Config, ec2Client ec2Client) ([]string, error) {
	regionResult, e := ec2Client.DescribeRegions(&ec2.DescribeRegionsInput{})
	if e != nil {
		return nil, e
	}
	log.Debugf("[AWS] Processing regions (%d): [%s]", len(regionResult.Regions), regionResult.Regions)
	regions := make([]string, 0)
	for _, region := range regionResult.Regions {
		if cfg.AwsExcludedRegions[strings.ToLower(*region.RegionName)] {
			log.Infof("[AWS] Skipping CloudFormation fetch from region: %s", *region.RegionName)
			continue
		}
		regions = append(regions, *region.RegionName)
	}
	log.Infof("[AWS] Available regions: %v", regions)
	return regions, nil
}

func getNameIDPairs(instances []*types.Instance) (instIDNames map[string]string, instanceIDs []*string) {
	instIDNames = map[string]string{}
	for _, inst := range instances {
		instIDNames[inst.ID] = inst.Name
		instanceIDs = append(instanceIDs, &inst.ID)
	}
	return
}

// logError logs err at the place it happens and returns it. The action logs the returned errors only when the whole
// batch has finished, so without this line a run that is cancelled in the meantime would lose the failure.
func logError(err error) error {
	log.Errorf("[AWS] %s", err)
	return err
}

// compactInstanceNames returns the instances as a comma separated list of "id:name" pairs, for logs and error messages.
func compactInstanceNames(instanceIDs []*string, instIDNames map[string]string) string {
	names := make([]string, 0, len(instanceIDs))
	for _, instanceID := range instanceIDs {
		id := aws.StringValue(instanceID)
		names = append(names, fmt.Sprintf("%s:%s", id, instIDNames[id]))
	}
	return strings.Join(names, ", ")
}

func removeInstance(originalIDs []*string, instanceID *string) (instanceIDs []*string) {
	for _, ID := range originalIDs {
		if *ID != *instanceID {
			instanceIDs = append(instanceIDs, ID)
		}
	}
	return
}

func containsID(instanceIDs []*string, instanceID *string) bool {
	found := false
	for _, ID := range instanceIDs {
		if *ID == *instanceID {
			found = true
			break
		}
	}
	return found
}

func newIamClient() (*iam.IAM, error) {
	awsSession, err := newSession(nil)
	if err != nil {
		return nil, err
	}
	return iam.New(awsSession), nil
}

func newRdsClient(region string) (*rds.RDS, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return rds.New(awsSession), nil
}

func newEc2Client(region string) (*ec2.EC2, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return ec2.New(awsSession), nil
}

func newStsClient(region string) (*sts.STS, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
		// Some regions resolve to the global sts.amazonaws.com endpoint by default, while the
		// HTTP client's circuit breaker is keyed by region. An unreachable global endpoint would
		// then mark the whole region unreachable, so the regional endpoint is enforced here.
		config.STSRegionalEndpoint = endpoints.RegionalSTSEndpoint
	})
	if err != nil {
		return nil, err
	}
	return sts.New(awsSession), nil
}

func newS3Client(region string) (*s3.S3, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return s3.New(awsSession), nil
}

func newAutoscalingClient(region string) (*autoscaling.AutoScaling, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return autoscaling.New(awsSession), nil
}

func newCloudTrailClient(region string) (*cloudtrail.CloudTrail, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return cloudtrail.New(awsSession), nil
}

func newCloudFormationClient(region string) (*cloudformation.CloudFormation, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return cloudformation.New(awsSession), nil
}

func newCloudWatchClient(region string) (*cloudwatch.CloudWatch, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return cloudwatch.New(awsSession), nil
}

func newElbClient(region string) (*elb.ELBV2, error) {
	awsSession, err := newSession(func(config *aws.Config) {
		config.Region = &region
	})
	if err != nil {
		return nil, err
	}
	return elb.New(awsSession), nil
}

func NewThrottledTransport(rateLimiter *rate.Limiter, transportWrap http.RoundTripper) http.RoundTripper {
	return &ThrottledTransport{
		roundTripperWrap: transportWrap,
		ratelimiter:      rateLimiter,
	}
}

func (c *ThrottledTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	err := c.ratelimiter.Wait(r.Context())
	if err != nil {
		return nil, err
	}
	return c.roundTripperWrap.RoundTrip(r)
}

// newHTTPTransport returns an http.Transport with bounded dial, TLS handshake and
// response header timeouts, honoring proxy settings from the environment.
func newHTTPTransport(dialTimeout, responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          100,
	}
}

func newSession(configure func(*aws.Config)) (*session.Session, error) {
	maxRetries := MAX_RETRIES
	config := aws.Config{
		MaxRetries: &maxRetries,
	}
	if configure != nil {
		configure(&config)
	}
	// The circuit breaker wraps the throttled transport, so calls to a region
	// already known to be unreachable fail fast without waiting on the limiter.
	config.HTTPClient = &http.Client{
		Transport: &regionCircuitBreaker{
			region: aws.StringValue(config.Region),
			next:   NewThrottledTransport(rateLimiter, newHTTPTransport(awsHTTPDialTimeout, awsHTTPResponseHeaderTimeout)),
		},
	}
	sess, err := session.NewSession(&config)
	if err != nil {
		return nil, err
	}
	sess.Handlers.Send.PushBack(func(r *request.Request) {
		if r.Error != nil && isRegionUnreachable(r.Error) {
			r.Retryable = aws.Bool(false)
		}
	})
	return sess, nil
}

// unreachableRegions holds the regions (string -> struct{}) whose endpoints
// failed to connect. Every later API call to them fails immediately.
var unreachableRegions sync.Map

var errRegionUnreachable = errors.New("region is unreachable")

// regionCircuitBreaker short-circuits requests to a region after its first
// connection-phase failure (dial error or DNS failure). An empty region
// (global clients such as IAM) is a pass-through.
type regionCircuitBreaker struct {
	region string
	next   http.RoundTripper
}

func (b *regionCircuitBreaker) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.region == "" {
		return b.next.RoundTrip(r)
	}
	if _, ok := unreachableRegions.Load(b.region); ok {
		return nil, fmt.Errorf("%w: %s", errRegionUnreachable, b.region)
	}
	resp, err := b.next.RoundTrip(r)
	// A cancelled/expired request context is the caller's doing, not the region's.
	if err != nil && r.Context().Err() == nil && isConnectionFailure(err) {
		if _, loaded := unreachableRegions.LoadOrStore(b.region, struct{}{}); !loaded {
			log.Warnf("[AWS] Region %s is unreachable (%s), skipping further API calls to it", b.region, err)
		}
		// Wrap the sentinel so the SDK does not retry this attempt either.
		return resp, fmt.Errorf("%w: %s: %w", errRegionUnreachable, b.region, err)
	}
	return resp, err
}

// isConnectionFailure reports whether err happened while establishing the
// connection (TCP dial or DNS resolution), as opposed to TLS, response header
// timeouts or HTTP status errors. Note: a dial timeout matches
// context.DeadlineExceeded via errors.Is, so cancellation is checked by the
// caller on the request context instead.
func isConnectionFailure(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// isRegionUnreachable reports whether err (possibly wrapped by the SDK in
// awserr.Error, which does not implement Unwrap) stems from an unreachable region.
func isRegionUnreachable(err error) bool {
	for err != nil {
		if errors.Is(err, errRegionUnreachable) {
			return true
		}
		awsErr, ok := err.(awserr.Error)
		if !ok {
			return false
		}
		err = awsErr.OrigErr()
	}
	return false
}

func newInstance(cfg *config.Config, cloudType types.CloudType, inst *ec2.Instance) *types.Instance {
	tags := getEc2Tags(inst.Tags)
	var name string
	if n, ok := tags["Name"]; ok {
		name = n
	} else {
		name = *inst.InstanceId
	}
	ephemeral := false
	if inst.InstanceLifecycle != nil && strings.ToLower(*inst.InstanceLifecycle) == "spot" {
		ephemeral = true
	}
	return &types.Instance{
		ID:           *inst.InstanceId,
		Name:         name,
		Created:      getCreated(inst.LaunchTime),
		CloudType:    cloudType,
		Tags:         tags,
		Owner:        tags[cfg.OwnerLabel],
		Region:       getRegionFromAvailabilityZone(inst.Placement.AvailabilityZone),
		InstanceType: *inst.InstanceType,
		State:        getInstanceState(inst),
		Ephemeral:    ephemeral,
	}
}

func newStack(cfg *config.Config, cloudType types.CloudType, stack *cloudformation.Stack, region string) *types.Stack {
	tags := getCFTags(stack.Tags)
	return &types.Stack{
		ID:        *stack.StackId,
		Name:      *stack.StackName,
		Created:   getCreated(stack.CreationTime),
		CloudType: cloudType,
		Tags:      tags,
		Owner:     tags[cfg.OwnerLabel],
		Region:    region,
		State:     getCFState(stack),
		Metadata:  map[string]string{METADATA_TYPE: TYPE_CF},
	}
}

// The low byte represents the state. The high byte is an opaque internal value
// and should be ignored.
//
//   - 0 : pending
//
//   - 16 : running
//
//   - 32 : shutting-down
//
//   - 48 : terminated
//
//   - 64 : stopping
//
//   - 80 : stopped
func getInstanceState(instance *ec2.Instance) types.State {
	if instance.State == nil {
		return types.Unknown
	}
	switch *instance.State.Code {
	case 0, 16:
		return types.Running
	case 32, 48:
		return types.Terminated
	case 64, 80:
		return types.Stopped
	default:
		return types.Unknown
	}
}

func isTerminatedInstance(i *ec2.Instance) bool {
	return i.State != nil && (aws.StringValue(i.State.Name) == ec2.InstanceStateNameTerminated || aws.Int64Value(i.State.Code)&0xff == 48)
}

func getCFState(stack *cloudformation.Stack) types.State {
	if stack.StackStatus == nil {
		return types.Unknown
	}
	switch *stack.StackStatus {
	case cloudformation.StackStatusCreateFailed, cloudformation.StackStatusDeleteFailed:
		return types.Failed
	}
	return types.Running
}

func newDisk(cfg *config.Config, cloudType types.CloudType, volume *ec2.Volume) *types.Disk {
	tags := getEc2Tags(volume.Tags)
	var name string
	if n, ok := tags["Name"]; ok {
		name = n
	} else {
		name = *volume.VolumeId
	}
	return &types.Disk{
		ID:        *volume.VolumeId,
		Name:      name,
		State:     getVolumeState(volume),
		CloudType: cloudType,
		Region:    getRegionFromAvailabilityZone(volume.AvailabilityZone),
		Created:   getCreated(volume.CreateTime),
		Size:      *volume.Size,
		Type:      *volume.VolumeType,
		Owner:     tags[cfg.OwnerLabel],
		Tags:      tags,
	}
}

func newImage(cloudType types.CloudType, image *ec2.Image, region string) *types.Image {
	createdAt, err := utils.ConvertTimeLayout("2006-01-02T15:04:05.000Z", *image.CreationDate)
	if err != nil {
		log.Debugf("Failed to parse time: %s for image: %s", *image.CreationDate, *image.ImageId)
		createdAt = time.Now()
	}

	return &types.Image{
		ID:        *image.ImageId,
		Name:      *image.Name,
		CloudType: cloudType,
		Region:    region,
		Created:   createdAt,
		Tags:      getEc2Tags(image.Tags),
	}
}

func newDatabase(cfg *config.Config, cloudType types.CloudType, rds rds.DBInstance, tagList *rds.ListTagsForResourceOutput) *types.Database {
	tags := getRdsTags(tagList)
	return &types.Database{
		ID:           *rds.DbiResourceId,
		Name:         *rds.DBInstanceIdentifier,
		Created:      getCreated(rds.InstanceCreateTime),
		Region:       getRegionFromAvailabilityZone(rds.AvailabilityZone),
		InstanceType: *rds.DBInstanceClass,
		State:        getDatabaseState(rds),
		Owner:        tags[cfg.OwnerLabel],
		Tags:         tags,
		CloudType:    cloudType,
	}
}

func getCreated(created *time.Time) time.Time {
	if created != nil {
		return *created
	} else {
		// creation is in progress
		return time.Now()
	}
}

func getVolumeState(volume *ec2.Volume) types.State {
	switch *volume.State {
	case "available":
		return types.Unused
	case "in-use":
		return types.InUse
	default:
		return types.Unknown
	}
}

func getDatabaseState(rds rds.DBInstance) types.State {
	switch *rds.DBInstanceStatus {
	case "available":
		return types.Running
	case "stopped":
		return types.Stopped
	default:
		return types.Unknown
	}
}

func getAlarmState(alarm cloudwatch.MetricAlarm) types.State {
	switch *alarm.StateValue {
	case cloudwatch.StateValueOk, cloudwatch.StateValueAlarm:
		return types.InUse
	case cloudwatch.StateValueInsufficientData:
		return types.Unused
	default:
		return types.Unknown
	}
}

func getEc2Tags(ec2Tags []*ec2.Tag) types.Tags {
	tags := make(types.Tags, 0)
	for _, t := range ec2Tags {
		tags[*t.Key] = *t.Value
	}
	return tags
}

func getElbTags(elbTags []*elb.Tag) types.Tags {
	tags := make(types.Tags, 0)
	for _, t := range elbTags {
		if t != nil && aws.StringValue(t.Key) != "" {
			tags[aws.StringValue(t.Key)] = aws.StringValue(t.Value)
		}
	}
	return tags
}

func getCFTags(cfTags []*cloudformation.Tag) types.Tags {
	tags := make(types.Tags, 0)
	for _, t := range cfTags {
		tags[*t.Key] = *t.Value
	}
	return tags
}

func getRdsTags(tagList *rds.ListTagsForResourceOutput) types.Tags {
	tags := make(types.Tags, 0)
	if tagList != nil && len(tagList.TagList) > 0 {
		for _, t := range tagList.TagList {
			tags[*t.Key] = *t.Value
		}
	}
	return tags
}

func getRegionFromAvailabilityZone(az *string) string {
	if az == nil || len(*az) < 1 {
		return ""
	}
	return (*az)[0 : len(*az)-1]
}
