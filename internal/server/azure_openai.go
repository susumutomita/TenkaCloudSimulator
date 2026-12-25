package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/openai"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newAzureOpenAI opens Azure OpenAI on the local backend that the operator
// chose for Bedrock Runtime. Without one, runtime is nil and nothing answers.
func newAzureOpenAI(runtime *aws.BedrockRuntime) func(*sql.DB, CloudStorageConfig, *arm.Engine) (azureDataPlane, error) {
	return func(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
		const name = "azure-openai"
		settings := openai.Config{Catalog: catalog}
		settings.Owner, settings.Subject, settings.Resource = cfg.AzureOwner, azureDataOwner, catalogued(catalog, openai.ResourceType)
		if runtime != nil {
			settings.Model = func(key string) openai.Generate { return runtime.Mapped(key) }
		}
		handler, err := openai.New(db, settings)
		return azureDataPlane{name: name, title: "Azure OpenAI", handler: handler, reference: openai.Reference(provider.Prefix + name), capability: map[string]any{
			"endpoint": provider.Prefix + name + "/{account}", "apiVersion": openai.APIVersion, "operations": openai.Operations(), "bounds": openai.Bounds, "enabled": runtime != nil,
		}}, err
	}
}
