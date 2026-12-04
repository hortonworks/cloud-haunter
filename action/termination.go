package action

import (
	"errors"
	"fmt"
	"sync"

	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
)

// NewTermination returns the termination action implementation.
func NewTermination(cfg *config.Config) types.Action {
	return terminationAction{cfg}
}

type terminationAction struct {
	cfg *config.Config
}

func (a terminationAction) Execute(op types.OpType, filters []types.FilterType, items []types.CloudItem) error {
	wg := sync.WaitGroup{}
	wg.Add(len(a.cfg.CloudProviders))
	errChan := make(chan error, len(a.cfg.CloudProviders))
	for t, p := range a.cfg.CloudProviders {
		go func(cType types.CloudType, provider types.CloudProvider) {
			defer wg.Done()

			var cloudItems []*types.CloudItem
			for _, item := range items {
				if item.GetCloudType() == cType {
					i := item
					cloudItems = append(cloudItems, &i)
				}
			}

			if len(cloudItems) > 0 {
				log.Infof("[TERMINATION] Terminating %d items on %s: %s", len(cloudItems), cType, items)
				var errs []error

				item := *cloudItems[0]
				switch t := item.GetItem().(type) {
				case types.Instance:
					errs = terminateInstances(provider, cloudItems)
				case types.Stack:
					errs = terminateStacks(provider, cloudItems)
				case types.Disk:
					errs = deleteDisks(provider, cloudItems)
				case types.Image:
					errs = deleteImages(provider, cloudItems)
				case types.Alert:
					errs = deleteAlerts(provider, cloudItems)
				case types.Database:
					errs = deleteDatabases(provider, cloudItems)
				case types.Resource:
					errs = terminateResources(provider, cloudItems)
				default:
					errChan <- fmt.Errorf("[TERMINATION] operation on type %T is not allowed", t)
					return
				}

				if len(errs) != 0 {
					for _, err := range errs {
						log.Errorf("[TERMINATION] Failed to terminate %ss on %s, err: %s", item.GetType(), cType, err.Error())
						a.cfg.ErrorLog.Add("TERMINATION", cType, fmt.Errorf("failed to terminate %ss: %w", item.GetType(), err))
					}
				}
			}
		}(t, p())
	}
	wg.Wait()
	close(errChan)

	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func terminateInstances(provider types.CloudProvider, items []*types.CloudItem) []error {
	var instances []*types.Instance
	for _, item := range items {
		inst := (*item).GetItem().(types.Instance)
		instances = append(instances, &inst)
	}
	return provider.TerminateInstances(types.NewInstanceContainer(instances))
}

func terminateStacks(provider types.CloudProvider, items []*types.CloudItem) []error {
	var stacks []*types.Stack
	for _, item := range items {
		stack := (*item).GetItem().(types.Stack)
		stacks = append(stacks, &stack)
	}
	return provider.TerminateStacks(types.NewStackContainer(stacks))
}

func deleteDisks(provider types.CloudProvider, items []*types.CloudItem) []error {
	var disks []*types.Disk
	for _, item := range items {
		disk := (*item).GetItem().(types.Disk)
		disks = append(disks, &disk)
	}
	return provider.DeleteDisks(types.NewDiskContainer(disks))
}

func deleteImages(provider types.CloudProvider, items []*types.CloudItem) []error {
	var images []*types.Image
	for _, item := range items {
		image := (*item).GetItem().(types.Image)
		images = append(images, &image)
	}
	return provider.DeleteImages(types.NewImageContainer(images))
}

func deleteAlerts(provider types.CloudProvider, items []*types.CloudItem) []error {
	var alerts []*types.Alert
	for _, item := range items {
		alert := (*item).GetItem().(types.Alert)
		alerts = append(alerts, &alert)
	}
	return provider.DeleteAlerts(types.NewAlertContainer(alerts))
}

func deleteDatabases(provider types.CloudProvider, items []*types.CloudItem) []error {
	var databases []*types.Database
	for _, item := range items {
		database := (*item).GetItem().(types.Database)
		databases = append(databases, &database)
	}
	return provider.DeleteDatabases(types.NewDatabaseContainer(databases))
}

func terminateResources(provider types.CloudProvider, items []*types.CloudItem) []error {
	var resources []*types.Resource
	for _, item := range items {
		resource := (*item).GetItem().(types.Resource)
		resources = append(resources, &resource)
	}
	return provider.TerminateResources(types.NewResourceContainer(resources))
}
