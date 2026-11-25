package types

import "errors"

// CloudType type of the cloud
type CloudType string

func (ct CloudType) String() string {
	return string(ct)
}

const (
	// AWS cloud type
	AWS = CloudType("AWS")

	// AWS_GOV cloud type
	AWS_GOV = CloudType("AWS_GOV")

	// GCP cloud type
	GCP = CloudType("GCP")

	// AZURE cloud type
	AZURE = CloudType("AZURE")

	// DUMMY cloud type
	DUMMY = CloudType("DUMMY")
)

// CloudProvider interface for the functions that can be used as operations/actions on the cloud providers
type CloudProvider interface {
	GetAccountName() string
	GetInstances() ([]*Instance, error)
	StopInstances(*InstanceContainer) []error
	TerminateInstances(*InstanceContainer) []error
	StopDatabases(*DatabaseContainer) []error
	TerminateStacks(*StackContainer) []error
	DeleteAlerts(*AlertContainer) []error
	GetAccesses() ([]*Access, error)
	GetDatabases() ([]*Database, error)
	DeleteDatabases(*DatabaseContainer) []error
	GetDisks() ([]*Disk, error)
	DeleteDisks(*DiskContainer) []error
	GetImages() ([]*Image, error)
	DeleteImages(*ImageContainer) []error
	GetStacks() ([]*Stack, error)
	GetAlerts() ([]*Alert, error)
	GetStorages() ([]*Storage, error)
	CleanupStorages(storageContainer *StorageContainer, retentionDays int) []error
	GetResources() ([]*Resource, error)
	TerminateResources(*ResourceContainer) []error
}

// ErrNotSupported is wrapped by the error a provider returns for an operation it does not implement.
// It is not a failure of the provider, an operation skips it.
var ErrNotSupported = errors.New("not supported")

// ErrPartialResult is wrapped by the error a provider returns along with the items it could still collect, e.g. when
// some AWS regions failed but the others were listed completely. It is not a failure of the provider, an operation
// logs it and keeps the items.
var ErrPartialResult = errors.New("partial result")
