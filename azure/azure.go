package azure

import (
	"context"
	"errors"
	"fmt"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v8"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/postgresql/armpostgresqlflexibleservers/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage/v4"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/subscription/armsubscription"

	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hortonworks/cloud-haunter/utils"

	"sync"

	"github.com/Azure/azure-storage-blob-go/azblob"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
)

const (
	ResourceGroupName string = "ResourceGroupName"
	ScaleSetName      string = "ScaleSetName"

	// azureCreationTimeLabel lists the tag keys (in priority order) that hold an
	// instance's creation timestamp on Azure. Azure-specific and never overridden.
	azureCreationTimeLabel = "creation-timestamp,cb-creation-timestamp,cdp-creation-timestamp"
)

type azureProvider struct {
	cfg                    *config.Config
	subscriptionID         string
	vmClient               *armcompute.VirtualMachinesClient
	vmScaleSetClient       *armcompute.VirtualMachineScaleSetsClient
	vmScaleSetVMClient     *armcompute.VirtualMachineScaleSetVMsClient
	imageClient            *armcompute.ImagesClient
	rgClient               *armresources.ResourceGroupsClient
	dbClient               *armpostgresqlflexibleservers.ServersClient
	subscriptionClient     *armsubscription.SubscriptionsClient
	storageAccountClient   armstorage.AccountsClient
	storageContainerClient armstorage.BlobContainersClient
	// resClient      resources.Client
	resourceClient *armresources.Client
	costClient     *costQueryClient
}

// Register wires the Azure provider into the cloud-provider registry with the
// given config injected. main calls it once after building the config, so the
// provider is constructed with its dependencies instead of reading package
// globals or being mutated by a setter. Client initialization is deferred to
// first use and memoized.
func Register(cfg *config.Config) {
	subscriptionID := os.Getenv("AZURE_SUBSCRIPTION_ID")
	if len(subscriptionID) == 0 {
		log.Warn("[AZURE] AZURE_SUBSCRIPTION_ID environment variable is missing")
		return
	}
	p := &azureProvider{cfg: cfg}
	var once sync.Once
	cfg.CloudProviders[types.AZURE] = func() types.CloudProvider {
		once.Do(func() {
			log.Debug("[AZURE] Trying to prepare")
			if err := p.init(subscriptionID, azidentity.NewEnvironmentCredential); err != nil {
				panic("[AZURE] Failed to initialize provider: " + err.Error())
			}
			log.Info("[AZURE] Successfully prepared")
		})
		return p
	}
}

func (p *azureProvider) init(subscriptionID string,
	credentialProvider func(*azidentity.EnvironmentCredentialOptions) (*azidentity.EnvironmentCredential, error)) error {

	credential, err := credentialProvider(nil)
	if err != nil {
		log.Error("[AZURE] Failed to initialize credential: " + err.Error())
		return err
	}

	clientFactory, err := armstorage.NewClientFactory(subscriptionID, credential, nil)
	if err != nil {
		log.Fatalf("failed to create client: %v", err)
	}

	p.subscriptionID = subscriptionID
	p.storageAccountClient = *clientFactory.NewAccountsClient()
	p.storageContainerClient = *clientFactory.NewBlobContainersClient()

	if p.vmClient, err = armcompute.NewVirtualMachinesClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.vmScaleSetClient, err = armcompute.NewVirtualMachineScaleSetsClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.vmScaleSetVMClient, err = armcompute.NewVirtualMachineScaleSetVMsClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.imageClient, err = armcompute.NewImagesClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.rgClient, err = armresources.NewResourceGroupsClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.dbClient, err = armpostgresqlflexibleservers.NewServersClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.subscriptionClient, err = armsubscription.NewSubscriptionsClient(credential, nil); err != nil {
		return err
	}
	if p.resourceClient, err = armresources.NewClient(subscriptionID, credential, nil); err != nil {
		return err
	}
	if p.costClient, err = newCostQueryClient(credential, &arm.ClientOptions{ClientOptions: policy.ClientOptions{Retry: throttledCostQueryRetry}}); err != nil {
		return err
	}
	return nil
}

func (p azureProvider) GetAccountName() string {
	if result, err := p.subscriptionClient.Get(context.Background(), p.subscriptionID, nil); err != nil {
		log.Errorf("[AZURE] Failed to retrieve subscription info, err: %s", err.Error())
	} else {
		displayName := result.DisplayName
		if displayName != nil {
			return *displayName
		}
	}
	return p.subscriptionID
}

func (p azureProvider) GetStacks() ([]*types.Stack, error) {
	log.Debug("[AZURE] Fetching resource groups")

	resourceGroups := p.rgClient.NewListPager(nil)
	var stacks []*types.Stack
	for i := 0; resourceGroups.More(); i++ {
		log.Infof("[AZURE] Fetching resource groups, round: %d", i+1)
		page, err := resourceGroups.NextPage(context.Background())
		if err != nil {
			log.Errorf("[AZURE] Failed to fetch resource groups, err: %s", err.Error())
			break
		}
		for _, rg := range page.Value {
			stacks = append(stacks, newStack(*rg, p.cfg.OwnerLabel))
		}
	}

	return stacks, nil
}

// logError logs err at the place it happens and returns it. The action logs the returned errors only when the whole
// batch has finished, so without this line a run that is cancelled in the meantime would lose the failure.
func logError(err error) error {
	log.Errorf("[AZURE] %s", err)
	return err
}

func (p azureProvider) GetResources() ([]*types.Resource, error) {
	return nil, fmt.Errorf("[AZURE] Getting resources: %w", types.ErrNotSupported)
}

func (p azureProvider) GetInstances() ([]*types.Instance, error) {
	log.Debug("[AZURE] Fetching instances")

	vms := p.vmClient.NewListAllPager(nil)
	var vmList []*armcompute.VirtualMachine
	for vms.More() {
		log.Infof("[AZURE] fetching next page of instances")
		page, err := vms.NextPage(context.Background())
		if err != nil {
			log.Errorf("[AZURE] Failed to fetch the next instance list, err: %s", err.Error())
			break
		}
		vmList = append(vmList, page.Value...)
	}
	log.Infof("Total number of instances: %d", len(vmList))

	scaleSets := p.vmScaleSetClient.NewListAllPager(nil)
	var scaleSetList []*armcompute.VirtualMachineScaleSet
	for scaleSets.More() {
		log.Infof("[AZURE] fetching next page of scale sets")
		page, err := scaleSets.NextPage(context.Background())
		if err != nil {
			log.Errorf("[AZURE] Failed to fetch the next scale set list, err: %s", err.Error())
			break
		}
		scaleSetList = append(scaleSetList, page.Value...)
	}
	log.Infof("Total number of scale sets: %d", len(scaleSetList))

	wg := sync.WaitGroup{}
	wg.Add(len(vmList) + len(scaleSetList))
	instanceChan := make(chan interface{})

	for _, vm := range vmList {
		go func(vm armcompute.VirtualMachine) {
			defer wg.Done()

			resourceGroupName, _ := getResourceGroupName(*vm.ID)
			instanceName := *vm.Name
			if len(resourceGroupName) != 0 {
				log.Debugf("[AZURE] Fetch instance view of instance: %s", instanceName)
				if viewResult, err := p.vmClient.InstanceView(context.Background(), resourceGroupName, instanceName, nil); err != nil {
					log.Errorf("[AZURE] Failed to fetch the instance view of %s, err: %s", instanceName, err.Error())
				} else {
					instanceChan <- azureInstance{vm, viewResult, resourceGroupName}
				}
			} else {
				log.Errorf("[AZURE] Failed to find the resource group and name of instance: %s", instanceName)
			}
		}(*vm)
	}

	for _, ss := range scaleSetList {
		go func(scaleSet armcompute.VirtualMachineScaleSet) {
			defer wg.Done()

			resourceGroupName, _ := getResourceGroupName(*scaleSet.ID)
			if len(resourceGroupName) != 0 {
				ssVms := p.vmScaleSetVMClient.NewListPager(resourceGroupName, *scaleSet.Name, nil)
				for ssVms.More() {
					page, err := ssVms.NextPage(context.Background())
					if err != nil {
						// the pager doesn't move past a failed page, so without the break a lasting error would loop forever
						log.Errorf("[AZURE] Failed to fetch the instances of scale set %s in resource group %s, its remaining instances are left out, err: %s",
							*scaleSet.Name, resourceGroupName, err.Error())
						break
					}
					for _, vm := range page.Value {
						if viewResult, err := p.vmScaleSetVMClient.GetInstanceView(context.Background(), resourceGroupName, *scaleSet.Name, *vm.InstanceID, nil); err != nil {
							log.Errorf("[AZURE] Failed to fetch the instance view of %s, err: %s", *vm.Name, err.Error())
						} else {
							instanceChan <- azureScaleSetInstance{*vm, viewResult, resourceGroupName, *scaleSet.Name, scaleSet.Tags}
						}
					}
				}
			} else {
				log.Errorf("[AZURE] Failed to find the resource group and name of scale set: %s", *scaleSet.Name)
			}
		}(*ss)
	}

	go func() {
		wg.Wait()
		close(instanceChan)
	}()

	var instances []*types.Instance
	for inst := range instanceChan {
		switch inst.(type) {
		case azureInstance:
			instances = append(instances, newInstanceByVM(inst.(azureInstance), p.cfg.OwnerLabel))
		case azureScaleSetInstance:
			instances = append(instances, newInstanceByScaleSetVM(inst.(azureScaleSetInstance), p.cfg.OwnerLabel))
		}
	}

	ignoredGroups := p.getIgnoredResourceGroupsOrEmpty()
	for _, instance := range instances {
		markIgnoredResourceGroup(instance.Metadata, ignoredGroups)
	}
	return instances, nil
}

type azureInstance struct {
	instance          armcompute.VirtualMachine
	instanceView      armcompute.VirtualMachinesClientInstanceViewResponse
	resourceGroupName string
}

type azureScaleSetInstance struct {
	instance          armcompute.VirtualMachineScaleSetVM
	instanceView      armcompute.VirtualMachineScaleSetVMsClientGetInstanceViewResponse
	resourceGroupName string
	scaleSetName      string
	tagMap            map[string]*string
}

func (p azureProvider) GetDisks() ([]*types.Disk, error) {
	return nil, fmt.Errorf("[AZURE] Getting disks: %w", types.ErrNotSupported)
}

func (p azureProvider) DeleteDisks(*types.DiskContainer) []error {
	return []error{errors.New("[AZURE] Disk deletion is not supported")}
}

func (p azureProvider) GetImages() ([]*types.Image, error) {
	log.Debug("[AZURE] Fetching images")
	imageResult := p.imageClient.NewListPager(nil)

	var images []*types.Image
	for imageResult.More() {
		page, err := imageResult.NextPage(context.Background())
		if err != nil {
			log.Errorf("[AZURE] Failed to fetch the images, err: %s", err.Error())
			break
		}
		for _, image := range page.Value {
			images = append(images, newImage(*image))
		}
	}

	return images, nil
}

func (p azureProvider) DeleteImages(images *types.ImageContainer) []error {
	log.Debug("[AZURE] Delete images")
	var imagesToDelete []azureImage
	for _, image := range images.Get(types.AZURE) {
		resourceGroup, name := getImageResourceGroupAndName(image.ID)
		imagesToDelete = append(imagesToDelete, azureImage{image, resourceGroup, name})
	}
	var existingImages []armcompute.Image
	existingImagesPager := p.imageClient.NewListPager(nil)
	for existingImagesPager.More() {
		page, err := existingImagesPager.NextPage(context.Background())
		if err != nil {
			return []error{errors.New("Failed to fetch available images, err: " + err.Error())}
		}
		for _, image := range page.Value {
			existingImages = append(existingImages, *image)
		}
	}
	return deleteImages(imagesClient{p.imageClient}, imagesToDelete, existingImages, p.cfg.DryRun)
}

type imagesClient struct {
	*armcompute.ImagesClient
}

type azureImage struct {
	*types.Image
	resourceGroup string
	name          string
}

// vmDeleteClient is the narrow slice of *armcompute.VirtualMachinesClient that
// the terminate path uses. Depending on the interface (rather than the concrete
// SDK client) lets tests supply a fake without touching the Azure SDK.
type vmDeleteClient interface {
	BeginDelete(ctx context.Context, resourceGroupName string, vmName string, options *armcompute.VirtualMachinesClientBeginDeleteOptions) (*runtime.Poller[armcompute.VirtualMachinesClientDeleteResponse], error)
}

func (p azureProvider) TerminateInstances(instanceContainer *types.InstanceContainer) []error {
	log.Debugf("[AZURE] Terminating instances")
	return terminateInstances(p.vmClient, instanceContainer.Get(types.AZURE), p.cfg.DryRun)
}

// terminateInstances deletes each instance through the given client, honouring
// dry-run and aggregating any errors. It is the testable core of
// TerminateInstances: the thin method above only supplies the real SDK client.
func terminateInstances(client vmDeleteClient, instances []*types.Instance, dryRun bool) []error {
	wg := sync.WaitGroup{}
	wg.Add(len(instances))
	errChan := make(chan error)
	sem := make(chan bool, 5)

	for _, instance := range instances {
		go func(instance types.Instance) {
			sem <- true
			defer func() {
				defer wg.Done()
				<-sem
			}()

			if dryRun {
				log.Infof("[AZURE] Dry-run set, instance is not terminated: %s", instance.Name)
			} else {
				log.Infof("[AZURE] Terminating instance %s", instance.Name)
				_, err := client.BeginDelete(context.Background(), instance.Metadata[ResourceGroupName], instance.Name, nil)
				if err != nil {
					log.Errorf("[AZURE] Failed to terminate instance %s in resource group %s, err: %s", instance.Name, instance.Metadata[ResourceGroupName], err.Error())
					errChan <- fmt.Errorf("failed to terminate instance %s in resource group %s: %w", instance.Name, instance.Metadata[ResourceGroupName], err)
				} else {
					log.Debugf("[AZURE] Instance stopped: %s", instance.Name)
				}
			}

		}(*instance)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var ers []error
	for err := range errChan {
		ers = append(ers, err)
	}
	return ers
}

func (p azureProvider) TerminateStacks(stacks *types.StackContainer) []error {
	log.Debug("[AZURE] Delete resource groups")

	azureStacks := stacks.Get(types.AZURE)
	var errs []error

	for _, rg := range azureStacks {
		rgName := rg.Name
		log.Infof("[AZURE] Delete resource group: %s", rgName)
		if p.cfg.DryRun {
			log.Infof("[AZURE] Dry-run set, resource group is not deleted: %s", rgName)
		} else {
			_, err := p.rgClient.BeginDelete(context.Background(), rgName, nil)
			if err != nil {
				if strings.Contains(err.Error(), "ScopeLocked") {
					log.Warnf("[AZURE] Resource group %s has a resource lock, so it can not be deleted", rgName)
				} else {
					errs = append(errs, logError(fmt.Errorf("failed to delete resource group %s: %w", rgName, err)))
				}
			}
		}
	}

	return errs
}

func (p azureProvider) TerminateResources(*types.ResourceContainer) []error {
	return []error{errors.New("[AZURE] Terminate resources is not supported yet")}
}

// vmDeallocateClient and scaleSetVMDeallocateClient are the narrow slices of the VM and
// scale-set VM SDK clients that the stop path uses, so tests can supply fakes.
type vmDeallocateClient interface {
	BeginDeallocate(ctx context.Context, resourceGroupName string, vmName string, options *armcompute.VirtualMachinesClientBeginDeallocateOptions) (*runtime.Poller[armcompute.VirtualMachinesClientDeallocateResponse], error)
}

type scaleSetVMDeallocateClient interface {
	BeginDeallocate(ctx context.Context, resourceGroupName string, vmScaleSetName string, instanceID string, options *armcompute.VirtualMachineScaleSetVMsClientBeginDeallocateOptions) (*runtime.Poller[armcompute.VirtualMachineScaleSetVMsClientDeallocateResponse], error)
}

func (p azureProvider) StopInstances(instances *types.InstanceContainer) []error {
	return stopInstances(p.vmClient, p.vmScaleSetVMClient, instances.Get(types.AZURE), p.cfg.DryRun)
}

// stopInstances deallocates standalone and scale-set VMs, honouring dry-run and aggregating any errors.
func stopInstances(vmClient vmDeallocateClient, scaleSetVMClient scaleSetVMDeallocateClient, azureInstances []*types.Instance, dryRun bool) []error {
	log.Debugf("[AZURE] Stopping instances (%d): %v", len(azureInstances), azureInstances)
	wg := sync.WaitGroup{}
	wg.Add(len(azureInstances))
	errChan := make(chan error)
	sem := make(chan bool, 5)

	for _, i := range azureInstances {
		go func(instance *types.Instance) {
			sem <- true
			defer func() {
				wg.Done()
				<-sem
			}()

			if dryRun {
				log.Infof("[AZURE] Dry-run set, instance is not stopped: %s", instance.Name)
				return
			}

			log.Debugf("[AZURE] Stopping instance: %s", instance.Name)
			var err error
			if _, ok := instance.Metadata[ScaleSetName]; ok {
				_, err = scaleSetVMClient.BeginDeallocate(context.Background(), instance.Metadata[ResourceGroupName], instance.Metadata[ScaleSetName], getScaleSetVMInstanceID(instance.Name), nil)
			} else {
				_, err = vmClient.BeginDeallocate(context.Background(), instance.Metadata[ResourceGroupName], instance.Name, nil)
			}
			if err != nil {
				errChan <- logError(fmt.Errorf("failed to stop instance %s in resource group %s: %w", instance.Name, instance.Metadata[ResourceGroupName], err))
			} else {
				log.Debugf("[AZURE] Instance stopped: %s", instance.Name)
			}
		}(i)
	}

	go func() {
		wg.Wait()
		close(errChan)
	}()

	var ers []error
	for err := range errChan {
		ers = append(ers, err)
	}
	return ers
}

func (p azureProvider) StopDatabases(databases *types.DatabaseContainer) (errs []error) {
	log.Debugf("[AZURE] Stop databases: %v", databases)

	for _, database := range databases.Get(types.AZURE) {
		log.Debugf("[AZURE] Stopping database: %s", database.Name)
		if p.cfg.DryRun {
			log.Infof("[AZURE] Dry-run set, database is not stopped: %s", database.Name)
		} else {
			_, err := p.dbClient.BeginStop(context.Background(), database.Metadata[ResourceGroupName], database.Name, nil)
			if err != nil {
				log.Errorf("[AZURE] Failed to stop database %s in resource group %s, err: %s", database.Name, database.Metadata[ResourceGroupName], err.Error())
				errs = append(errs, fmt.Errorf("failed to stop database %s in resource group %s: %w", database.Name, database.Metadata[ResourceGroupName], err))
				continue
			}
		}
	}
	return errs
}

func (p azureProvider) GetAccesses() ([]*types.Access, error) {
	return nil, fmt.Errorf("[AZURE] Getting accesses: %w", types.ErrNotSupported)
}

func (p azureProvider) GetDatabases() ([]*types.Database, error) {
	log.Debugf("[AZURE] Fetching Azure databases")

	var databases []*types.Database
	serverPager := p.dbClient.NewListPager(nil)
	for serverPager.More() {
		log.Debugf("[AZURE] Fetching database, next page")
		page, err := serverPager.NextPage(context.Background())
		if err != nil {
			log.Errorf("[AZURE] Failed to fetch databases, err: %v", err)
			break
		}
		for _, database := range page.Value {
			tags := make(types.Tags, len(database.Tags))
			for k, v := range database.Tags {
				tags[k] = *v
			}
			resourceGroup, _ := getResourceGroupName(*database.ID)
			databases = append(databases, &types.Database{
				ID:           *database.ID,
				Name:         *database.Name,
				Tags:         tags,
				Owner:        tags[p.cfg.OwnerLabel],
				Created:      getCreationTimeFromTags(tags, utils.ConvertTimeUnix),
				InstanceType: *database.SKU.Name,
				Region:       *database.Location,
				State:        convertDBStatusToState(*database.Properties.State),
				CloudType:    types.AZURE,
				Metadata:     map[string]string{ResourceGroupName: resourceGroup},
			})
		}
	}

	ignoredGroups := p.getIgnoredResourceGroupsOrEmpty()
	for _, database := range databases {
		markIgnoredResourceGroup(database.Metadata, ignoredGroups)
	}
	return databases, nil
}

func (p azureProvider) DeleteDatabases(databases *types.DatabaseContainer) []error {
	azureDatabases := databases.Get(types.AZURE)
	log.Debugf("[AZURE] Delete databases: %v", databases)

	wg := sync.WaitGroup{}
	wg.Add(len(azureDatabases))
	errChan := make(chan error)

	for _, database := range azureDatabases {

		go func(database *types.Database) {
			defer wg.Done()

			if p.cfg.DryRun {
				log.Infof("[AZURE] Dry-run set, database is not deleted: %s", database.Name)
			} else {
				_, err := p.dbClient.BeginDelete(context.Background(), database.Metadata[ResourceGroupName], database.Name, nil)
				if err != nil {
					log.Errorf("[AZURE] Failed to delete database %s in resource group %s, err: %s", database.Name, database.Metadata[ResourceGroupName], err.Error())
					errChan <- fmt.Errorf("failed to delete database %s in resource group %s: %w", database.Name, database.Metadata[ResourceGroupName], err)
				}
			}
		}(database)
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

func (p azureProvider) GetAlerts() ([]*types.Alert, error) {
	return nil, fmt.Errorf("[AZURE] Getting alerts: %w", types.ErrNotSupported)
}

func (p azureProvider) DeleteAlerts(*types.AlertContainer) []error {
	return []error{errors.New("[AZURE] Deleting alerts is not supported yet")}
}

func (p azureProvider) GetStorages() ([]*types.Storage, error) {
	accountListPager := p.storageAccountClient.NewListPager(nil)

	storages := []*types.Storage{}
	ctxbg := context.Background()
	for accountListPager.More() {
		page, err := accountListPager.NextPage(ctxbg)
		if err != nil {
			log.Errorf("[AZURE] Failed to get storage accounts next iteration, err: %s", err)
			return nil, err
		}

		for _, storageAccount := range page.Value {
			resourceGroup, resourceName := getResourceGroupName(*storageAccount.ID)
			tags := utils.ConvertTags(storageAccount.Tags)
			storage := &types.Storage{
				ID:        *storageAccount.ID,
				Name:      resourceName,
				Owner:     tags[p.cfg.OwnerLabel],
				Created:   *storageAccount.Properties.CreationTime,
				CloudType: types.AZURE,
				Tags:      tags,
				Region:    *storageAccount.Properties.PrimaryLocation,
				MetaData: map[string]string{
					ResourceGroupName: resourceGroup,
				},
			}

			storages = append(storages, storage)
		}
	}
	return storages, nil
}

func (p azureProvider) getContainerUrls(storage types.Storage) (*[]azblob.ContainerURL, error) {
	serviceUrl, err := p.getServiceUrl(storage)
	if err != nil {
		return nil, err
	}
	log.Debugf("[AZURE] Listing containers for storage account %s", storage.Name)
	containerUrls := []azblob.ContainerURL{}
	containerMarker := azblob.Marker{}
	for containerMarker.NotDone() {
		containers, err := serviceUrl.ListContainersSegment(context.Background(), containerMarker, azblob.ListContainersSegmentOptions{})
		if err != nil {
			log.Errorf("[AZURE] Failed to list containers for storage account %s, err: %s", storage.Name, err)
			return nil, err
		}
		for _, c := range containers.ContainerItems {
			containerUrls = append(containerUrls, serviceUrl.NewContainerURL(c.Name))
		}
		containerMarker = containers.NextMarker
	}
	log.Debugf("[AZURE] Storage account %s has %d containers", storage.Name, len(containerUrls))
	return &containerUrls, nil
}

func (p azureProvider) getServiceUrl(storage types.Storage) (*azblob.ServiceURL, error) {
	log.Debugf("[AZURE] Getting service url for storage account %s", storage.Name)
	keysResult, err := p.storageAccountClient.ListKeys(context.Background(), storage.MetaData[ResourceGroupName], storage.Name, nil)
	if err != nil {
		log.Errorf("[AZURE] Failed to list access keys for storage account %s, err: %s", storage.Name, err)
		return nil, err
	}
	//key := *(((*keysResult.Keys)[0]).Value)
	key := *(keysResult.Keys[0].Value)
	credential, err := azblob.NewSharedKeyCredential(storage.Name, key)
	if err != nil {
		log.Errorf("[AZURE] Failed to create credential for storage account %s, err: %s", storage.Name, err)
		return nil, err
	}
	url, err := url.Parse(fmt.Sprintf(`https://%s.blob.core.windows.net`, storage.Name))
	if err != nil {
		log.Errorf("[AZURE] Failed to create url for storage account %s, err: %s", storage.Name, err)
		return nil, err
	}
	serviceUrl := azblob.NewServiceURL(*url, azblob.NewPipeline(credential, azblob.PipelineOptions{}))
	log.Debugf("[AZURE] Service url for storage account %s is %s", storage.Name, serviceUrl.String())
	return &serviceUrl, nil
}

func (p azureProvider) getBlobsInContainer(storage types.Storage, containerUrl azblob.ContainerURL) (*[]azblob.BlobItemInternal, error) {
	log.Debugf("[AZURE] Getting blobs in storage account %s container %s", storage.Name, containerUrl.String())
	blobItems := []azblob.BlobItemInternal{}
	marker := azblob.Marker{}
	for marker.NotDone() {
		blobs, err := containerUrl.ListBlobsFlatSegment(context.Background(), marker, azblob.ListBlobsSegmentOptions{})
		if err != nil {
			log.Errorf("[AZURE] Failed to list blobs for storage account %s container %s, err: %s", storage.Name, containerUrl.String(), err)
			return nil, err
		}
		blobItems = append(blobItems, blobs.Segment.BlobItems...)
		marker = blobs.NextMarker
	}
	log.Debugf("[AZURE] Storage account %s container %s has %d blobs", storage.Name, containerUrl.String(), len(blobItems))
	return &blobItems, nil
}

func (p azureProvider) CleanupStorages(storageContainer *types.StorageContainer, retentionDays int) []error {
	retentionTime := time.Now().AddDate(0, 0, -retentionDays)
	log.Debugf("[AZURE] Cleaning up storages older than %s", retentionTime)

	wg := sync.WaitGroup{}
	errorChan := make(chan error)

	storages := storageContainer.Get(types.AZURE)
	storagesByRegion := map[string][]*types.Storage{}
	for _, storage := range storages {
		storagesByRegion[storage.Region] = append(storagesByRegion[storage.Region], storage)
	}
	wg.Add(len(storagesByRegion))

	for r, s := range storagesByRegion {
		go func(region string, storagesInRegion []*types.Storage) {
			defer wg.Done()

			for _, storage := range storagesInRegion {
				var cleanedUpStorage int64
				containerUrls, err := p.getContainerUrls(*storage)
				if err != nil {
					log.Errorf("[AZURE] Failed to get containers for storage account %s, err: %s", storage.Name, err)
					errorChan <- fmt.Errorf("failed to clean up storage account %s, its containers could not be listed: %w", storage.Name, err)
					continue
				}
				for _, containerUrl := range *containerUrls {
					blobs, err := p.getBlobsInContainer(*storage, containerUrl)
					if err != nil {
						log.Errorf("[AZURE] Failed to list blobs in container %s , err: %s", containerUrl.String(), err)
						errorChan <- fmt.Errorf("failed to clean up container %s of storage account %s, its blobs could not be listed: %w", containerUrl.String(), storage.Name, err)
						continue
					}
					for _, blob := range *blobs {
						if blob.Properties.CreationTime.Before(retentionTime) {
							log.Infof("[AZURE] Blob %s in storage account %s is older than %s", blob.Name, storage.Name, retentionTime)
							if !p.cfg.DryRun {
								_, err := containerUrl.NewBlobURL(blob.Name).Delete(context.Background(), azblob.DeleteSnapshotsOptionInclude, azblob.BlobAccessConditions{})
								if err != nil {
									log.Errorf("[AZURE] Failed to delete blob %s in storage account %s, err: %s", blob.Name, storage.Name, err.Error())
									errorChan <- fmt.Errorf("failed to delete blob %s in storage account %s: %w", blob.Name, storage.Name, err)
								} else {
									cleanedUpStorage += *blob.Properties.ContentLength
								}
							}
						}
					}
				}
				log.Infof("[AZURE] Cleaned up %s worth of files in storage account %s", utils.GetHumanReadableFileSize(cleanedUpStorage), storage.Name)
			}
		}(r, s)
	}

	go func() {
		wg.Wait()
		close(errorChan)
	}()

	var errs []error
	for err := range errorChan {
		errs = append(errs, err)
	}

	return errs
}

func deleteImages(imagesClient imagesClient, imagesToDelete []azureImage, existingImages []armcompute.Image, dryRun bool) []error {
	wg := sync.WaitGroup{}
	errorChan := make(chan error)
	for _, image := range existingImages {
		for _, imageToDelete := range imagesToDelete {
			if imageToDelete.name == *image.Name && imageToDelete.Region == *image.Location {
				resourceGroup, _ := getResourceGroupName(*image.ID)
				if resourceGroup == imageToDelete.resourceGroup {
					wg.Add(1)
					go func(i armcompute.Image, ai azureImage) {
						defer wg.Done()
						if dryRun {
							log.Infof("[AZURE] Dry-run set, image is not deleted: %s:%s, region: %s", *i.Name, ai.ID, *i.Location)
						} else {
							log.Infof("[AZURE] Delete image: %s", *i.ID)
							_, err := imagesClient.BeginDelete(context.Background(), resourceGroup, *i.Name, nil)
							if err != nil {
								log.Errorf("[AZURE] Unable to delete image: %s because: %s", ai.ID, err.Error())
								errorChan <- fmt.Errorf("failed to delete image %s: %w", ai.ID, err)
							}
						}
					}(image, imageToDelete)
				}
				break
			}
		}
	}
	go func() {
		wg.Wait()
		close(errorChan)
	}()

	var errs []error
	for err := range errorChan {
		errs = append(errs, err)
	}

	return errs
}

func getImageResourceGroupAndName(url string) (string, string) {
	uri := strings.Replace(url, "https://", "", 1)
	parts := strings.Split(uri, "/")

	return strings.Split(parts[0], ".")[0], parts[len(parts)-1]
}

func getResourceGroupName(resourceID string) (resourceGroupName, resourceName string) {
	if strings.Index(resourceID, "https://") == 0 {
		uri := strings.Replace(resourceID, "https://", "", 1)
		parts := strings.Split(uri, "/")

		return strings.Split(parts[0], ".")[0], parts[len(parts)-1]
	}
	instanceIDParts := strings.Split(resourceID, "/")
	// /subscriptions/<sub_id>/resourceGroups/<rg_name>/providers/Microsoft.Compute/<type>/<inst_name>
	if len(instanceIDParts) == 9 {
		return instanceIDParts[4], instanceIDParts[8]
	}
	return
}

func getScaleSetVMInstanceID(name string) string {
	parts := strings.Split(name, "_")
	return parts[len(parts)-1]
}

func newInstanceByVM(inst azureInstance, ownerLabel string) *types.Instance {
	vm := inst.instance
	view := inst.instanceView
	return newInstance(*vm.Name, *vm.ID, *vm.Location, string(*vm.Properties.HardwareProfile.VMSize), inst.resourceGroupName, getInstanceState(view.Statuses), vm.Tags, ownerLabel)
}

func newInstanceByScaleSetVM(inst azureScaleSetInstance, ownerLabel string) *types.Instance {
	instance := newInstance(*inst.instance.Name, *inst.instance.ID, *inst.instance.Location, string(*inst.instance.Properties.HardwareProfile.VMSize), inst.resourceGroupName, getScaleSetInstanceState(inst.instanceView), inst.tagMap, ownerLabel)
	instance.Metadata[ScaleSetName] = inst.scaleSetName
	return instance
}

func newImage(image armcompute.Image) *types.Image {
	return &types.Image{
		ID:        *image.ID,
		Name:      *image.Name,
		Region:    *image.Location,
		CloudType: types.AZURE,
		Tags:      utils.ConvertTags(image.Tags),
	}
}

func newInstance(name, ID, location, instanceType, resourceGroupName string, state types.State, tagMap map[string]*string, ownerLabel string) *types.Instance {
	tags := utils.ConvertTags(tagMap)
	return &types.Instance{
		Name:         name,
		ID:           ID,
		Created:      getCreationTimeFromTags(tags, utils.ConvertTimeUnix),
		CloudType:    types.AZURE,
		Tags:         tags,
		Owner:        tags[ownerLabel],
		Region:       location,
		InstanceType: instanceType,
		State:        state,
		Metadata:     map[string]string{ResourceGroupName: resourceGroupName},
	}
}

func getInstanceState(view []*armcompute.InstanceViewStatus) types.State {
	for _, v := range view {
		if v.Time == nil {
			return convertViewStatusToState(*v)
		}
	}
	return types.Unknown
}

func getScaleSetInstanceState(view armcompute.VirtualMachineScaleSetVMsClientGetInstanceViewResponse) types.State {
	for _, v := range view.Statuses {
		if v.Time == nil {
			return convertViewStatusToState(*v)
		}
	}
	return types.Unknown
}

// Possible values:
//
//	"PowerState/deallocated"
//	"PowerState/deallocating"
//	"PowerState/running"
//	"PowerState/starting"
//	"PowerState/stopped"
//	"PowerState/stopping"
//	"PowerState/unknown"
//
// The assumption is that the status without time is the currently active status
func convertViewStatusToState(actualStatus armcompute.InstanceViewStatus) types.State {
	switch *actualStatus.Code {
	case "PowerState/deallocated", "PowerState/deallocating":
		return types.Stopped
	case "PowerState/running", "PowerState/starting":
		return types.Running
	case "PowerState/stopped", "PowerState/stopping":
		return types.Stopped
	default:
		return types.Unknown
	}
}

// Possible values:

// ServerStateDisabled  = "Disabled"
// ServerStateDropping  = "Dropping"
// ServerStateReady     = "Ready"
// ServerStateStarting  = "Starting"
// ServerStateStopped   = "Stopped"
// ServerStateStopping  = "Stopping"
// ServerStateUpdating  = "Updating"
func convertDBStatusToState(state armpostgresqlflexibleservers.ServerState) types.State {
	switch state {
	case armpostgresqlflexibleservers.ServerStateStopped,
		armpostgresqlflexibleservers.ServerStateStopping:
		return types.Stopped
	case armpostgresqlflexibleservers.ServerStateReady,
		armpostgresqlflexibleservers.ServerStateStarting,
		armpostgresqlflexibleservers.ServerStateUpdating:
		return types.Running
	case armpostgresqlflexibleservers.ServerStateDropping,
		armpostgresqlflexibleservers.ServerStateDisabled:
		return types.Terminated
	default:
		return types.Unknown
	}
}

func getCreationTimeFromTags(tags types.Tags, convertTimeUnix func(unixTimestamp string) time.Time) time.Time {
	for _, label := range strings.Split(azureCreationTimeLabel, ",") {
		if creationTimestamp, ok := tags[label]; ok {
			return convertTimeUnix(creationTimestamp)
		}
	}
	return convertTimeUnix("0")
}

func newStack(rg armresources.ResourceGroup, ownerLabel string) *types.Stack {
	tags := utils.ConvertTags(rg.Tags)
	return &types.Stack{
		ID:        *rg.ID,
		Name:      *rg.Name,
		Created:   getCreationTimeFromTags(tags, utils.ConvertTimeUnix),
		Tags:      tags,
		Owner:     tags[ownerLabel],
		CloudType: types.AZURE,
		State:     types.Running,
		Region:    *rg.Location,
	}
}
