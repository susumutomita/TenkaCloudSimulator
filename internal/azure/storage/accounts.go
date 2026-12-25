// Package storage connects the storage accounts of the Azure Resource Manager
// catalog with the local Blob and Queue services, which keep the data.
package storage

import (
	"context"
	"database/sql"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/blob"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
)

// Config names the owner of every account and the paths of the services.
type Config struct {
	Owner, Environment  string
	BlobPath, QueuePath string // end with "/"
}

func (c Config) blobs(tx *sql.Tx, account string) blob.Account {
	return blob.OpenAccount(tx, blob.Config{Account: account, Owner: c.Owner, Environment: c.Environment})
}

// Exists reports whether the owner has an account, for the Queue service.
func (c Config) Exists(tx *sql.Tx, account string) (bool, error) {
	return c.blobs(tx, account).Exists()
}

// Connect gives the catalog the accounts, containers and queues.
func (c Config) Connect(engine *arm.Engine) {
	engine.Attach("Microsoft.Storage/storageAccounts", arm.Data{
		Create: func(tx *sql.Tx, name string) error { return c.blobs(tx, name).Create() },
		Delete: func(tx *sql.Tx, name string) error {
			if err := queue.OpenAccount(tx, name).Delete(); err != nil {
				return err
			}
			return c.blobs(tx, name).Delete()
		},
		Taken:     c.Exists,
		Endpoints: map[string]string{"properties.primaryEndpoints.blob": c.BlobPath, "properties.primaryEndpoints.queue": c.QueuePath},
	})
	engine.Keep("Microsoft.Storage/storageAccounts/blobServices/containers", arm.Rows{
		Get: func(tx *sql.Tx, account, name string) (map[string]any, error) {
			found, ok, err := c.blobs(tx, account).Container(name)
			if err != nil || !ok {
				return nil, err
			}
			return container(found), nil
		},
		Put: func(tx *sql.Tx, account, name string, properties map[string]any) error {
			return c.blobs(tx, account).PutContainer(name, metadata(properties))
		},
		Delete: func(tx *sql.Tx, account, name string) error { return c.blobs(tx, account).DeleteContainer(name) },
		List: func(tx *sql.Tx, account, prefix, after string, limit int) ([]map[string]any, error) {
			list, err := c.blobs(tx, account).Containers(context.Background(), prefix, after, limit)
			out := make([]map[string]any, len(list))
			for i, item := range list {
				out[i] = container(item)
			}
			return out, err
		},
	})
	engine.Keep("Microsoft.Storage/storageAccounts/queueServices/queues", arm.Rows{
		Get: func(tx *sql.Tx, account, name string) (map[string]any, error) {
			found, ok, err := queue.OpenAccount(tx, account).Queue(name)
			if err != nil || !ok {
				return nil, err
			}
			return map[string]any{"name": found.Name, "properties": map[string]any{"approximateMessageCount": found.Messages}}, nil
		},
		Put: func(tx *sql.Tx, account, name string, _ map[string]any) error {
			return queue.OpenAccount(tx, account).PutQueue(name)
		},
		Delete: func(tx *sql.Tx, account, name string) error { return queue.OpenAccount(tx, account).DeleteQueue(name) },
		List: func(tx *sql.Tx, account, prefix, after string, limit int) ([]map[string]any, error) {
			names, err := queue.OpenAccount(tx, account).Queues(prefix, after, limit)
			out := make([]map[string]any, len(names))
			for i, name := range names {
				out[i] = map[string]any{"name": name, "properties": map[string]any{}}
			}
			return out, err
		},
	})
}

// metadata is nil if the request does not name metadata.
func metadata(properties map[string]any) map[string]string {
	values, ok := properties["metadata"].(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for key, value := range values {
		out[key], _ = value.(string)
	}
	return out
}

// container states only what is true of every local container: it is private
// and has no lease, legal hold or immutability policy.
func container(c blob.Container) map[string]any {
	values := map[string]any{}
	for key, value := range c.Metadata {
		values[key] = value
	}
	return map[string]any{"name": c.Name, "etag": c.ETag, "properties": map[string]any{
		"metadata": values, "lastModifiedTime": c.Modified.UTC().Format(time.RFC3339), "publicAccess": "None",
		"leaseStatus": "Unlocked", "leaseState": "Available", "hasLegalHold": false, "hasImmutabilityPolicy": false,
	}}
}
