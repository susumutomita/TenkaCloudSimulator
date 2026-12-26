package main

import (
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

const (
	defaultBedrockTimeout     = time.Minute
	defaultBedrockConcurrency = 2
)

// bedrockCLIFlags holds parsed values only. It contacts no backend, opens no
// listener and reads no environment variable; run validates before startup.
type bedrockCLIFlags struct {
	backend, ollamaURL, appleHelper                                           string
	models, claudeModels                                                      []string
	timeout                                                                   time.Duration
	concurrency                                                               int
	backendSet, urlSet, appleHelperSet, modelsSet, timeoutSet, concurrencySet bool
}

// registerBedrockFlags adds the opt-in Bedrock Runtime flags. Every flag
// records that it was supplied, so disabled mode cannot silently ignore one,
// and a single-valued flag given twice is refused instead of overridden.
func registerBedrockFlags(set *flag.FlagSet) (*bedrockCLIFlags, error) {
	if set == nil {
		return nil, errors.New("Bedrock Runtime flag registration requires a flag set")
	}
	values := &bedrockCLIFlags{timeout: defaultBedrockTimeout, concurrency: defaultBedrockConcurrency}
	once := func(supplied *bool) error {
		if *supplied {
			return errors.New("may be given only once")
		}
		*supplied = true
		return nil
	}
	set.Func("bedrock-runtime-backend", "Enable Bedrock Runtime InvokeModel/Converse with an explicit local backend: ollama or apple (no cloud fallback)", func(value string) error {
		values.backend = value
		return once(&values.backendSet)
	})
	set.Func("bedrock-ollama-url", "Numeric-loopback Ollama URL (default "+inference.DefaultOllamaURL+"; no proxy, redirect or remote host)", func(value string) error {
		values.ollamaURL = value
		return once(&values.urlSet)
	})
	set.Func("bedrock-apple-helper", "Absolute path to the optional trusted macOS Foundation Models helper (Apple silicon, macOS 27+)", func(value string) error {
		values.appleHelper = value
		return once(&values.appleHelperSet)
	})
	set.Func("bedrock-model", "Repeatable operator mapping MODEL_ID=LOCAL_MODEL, for example anthropic.claude-3-haiku-20240307-v1:0=llama3.2:1b (models are never downloaded)", func(value string) error {
		values.models, values.modelsSet = append(values.models, value), true
		return nil
	})
	set.Func("claude-platform-model", "Repeatable operator mapping MODEL_ID=LOCAL_MODEL for Claude Platform on AWS, for example claude-sonnet-4-6=llama3.2:1b (the local model answers, not Claude)", func(value string) error {
		values.claudeModels, values.modelsSet = append(values.claudeModels, value), true
		return nil
	})
	set.Func("bedrock-runtime-timeout", "Per-request local generation deadline, "+inference.MinTimeout.String()+"–"+inference.MaxTimeout.String()+" (default "+defaultBedrockTimeout.String()+")", func(value string) error {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return errors.New("use a Go duration such as 90s")
		}
		values.timeout = parsed
		return once(&values.timeoutSet)
	})
	set.Func("bedrock-runtime-concurrency", fmt.Sprintf("Simultaneous local generations admitted, %d–%d (default %d); excess requests are throttled", inference.MinConcurrency, inference.MaxConcurrency, defaultBedrockConcurrency), func(value string) error {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("use an integer")
		}
		values.concurrency = parsed
		return once(&values.concurrencySet)
	})
	return values, nil
}

// validateBedrockFlags builds the trusted runtime or explains why it cannot.
// A selected backend that is unavailable fails startup; nothing falls back.
func validateBedrockFlags(values bedrockCLIFlags, unsafeNoAuth bool) (*aws.BedrockRuntime, error) {
	if !values.backendSet {
		if values.urlSet || values.appleHelperSet || values.modelsSet || values.timeoutSet || values.concurrencySet {
			return nil, errors.New("Bedrock Runtime flags require --bedrock-runtime-backend")
		}
		return nil, nil
	}
	if unsafeNoAuth {
		return nil, errors.New("--bedrock-runtime-backend requires authenticated access; cannot combine with --unsafe-no-auth")
	}
	var backend inference.Backend
	switch values.backend {
	case "ollama":
		if values.appleHelperSet {
			return nil, errors.New("--bedrock-apple-helper applies only to --bedrock-runtime-backend apple")
		}
		raw := values.ollamaURL
		if !values.urlSet {
			raw = inference.DefaultOllamaURL
		}
		ollama, err := inference.NewOllama(raw)
		if err != nil {
			return nil, fmt.Errorf("--bedrock-ollama-url: %w", err)
		}
		backend = ollama
	case "apple":
		if values.urlSet {
			return nil, errors.New("--bedrock-ollama-url applies only to --bedrock-runtime-backend ollama")
		}
		if !values.appleHelperSet {
			return nil, fmt.Errorf("--bedrock-runtime-backend apple: %w", inference.ErrAppleUnavailable)
		}
		apple, err := inference.NewAppleFoundationModels(values.appleHelper)
		if err != nil {
			return nil, fmt.Errorf("--bedrock-runtime-backend apple: %w", err)
		}
		backend = apple
	default:
		return nil, errors.New("--bedrock-runtime-backend must be ollama or apple")
	}
	if !values.modelsSet {
		return nil, errors.New("--bedrock-runtime-backend requires at least one --bedrock-model or --claude-platform-model MODEL_ID=LOCAL_MODEL mapping")
	}
	models, err := modelMappings("--bedrock-model", values.models)
	if err != nil {
		return nil, err
	}
	claude, err := modelMappings("--claude-platform-model", values.claudeModels)
	if err != nil {
		return nil, err
	}
	return aws.NewBedrockRuntime(aws.BedrockRuntimeConfig{Backend: backend, Models: models, ClaudeModels: claude, Timeout: values.timeout, Concurrency: values.concurrency})
}

func modelMappings(name string, values []string) (map[string]string, error) {
	models := make(map[string]string, len(values))
	for _, mapping := range values {
		id, local, ok := strings.Cut(mapping, "=")
		if !ok || id == "" || local == "" {
			return nil, fmt.Errorf("%s must be MODEL_ID=LOCAL_MODEL", name)
		}
		if _, duplicate := models[id]; duplicate {
			return nil, fmt.Errorf("%s maps %s more than once", name, id)
		}
		models[id] = local
	}
	return models, nil
}
