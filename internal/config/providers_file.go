package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ProvidersFileEnv names an optional YAML file of extra named providers
// (Plan #23 R6). It exists so that adding a vendor in the cluster is a
// ConfigMap change: the gateway image bakes configs/config.yaml, so a
// `providers.list` in that file cannot be changed without a rebuild, while a
// file mounted from a ConfigMap can.
//
// The file holds only the list, nothing else:
//
//	list:
//	  - name: ollama
//	    kind: openai
//	    base_url: http://ollama.tas-shared.svc.cluster.local:11434/v1
//	    api_key: ollama
//	    models: [{name: "qwen2.5:0.5b"}]
//	    pricing:
//	      "qwen2.5:0.5b": {input_per_1k: 0, output_per_1k: 0}
//
// Entries are appended to providers.list after the main config file. The file
// is read once, at startup: a change takes effect on the next pod start
// (`kubectl rollout restart`), never live.
const ProvidersFileEnv = "PROVIDERS_FILE"

// providersFile is the whole schema of the providers file. Unknown top-level
// keys are rejected, which keeps it a providers file and not a general config
// overlay.
type providersFile struct {
	List []ProviderEntry `yaml:"list"`
}

// reservedProviderNames are the legacy slots. A file entry may not take them
// over even when the slot is disabled for lack of a key: the file is additive,
// and "openai" silently meaning a different upstream depending on whether
// OPENAI_API_KEY is set would be a trap.
var reservedProviderNames = map[string]bool{"openai": true, "anthropic": true}

// loadProvidersFile appends the entries of the providers file at path to
// c.Providers.List. An empty path means no file; a path that is set but
// unreadable is an error, because a mount that silently went missing would
// otherwise remove a vendor without a word. An empty file or an empty list is
// fine.
func (c *Config) loadProvidersFile(path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s=%s: %w", ProvidersFileEnv, path, err)
	}

	var pf providersFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&pf); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("providers file %s: %w", path, err)
	}

	seen := map[string]bool{}
	for _, e := range c.Providers.List {
		seen[strings.TrimSpace(e.Name)] = true
	}
	for i, e := range pf.List {
		where := fmt.Sprintf("providers file %s list[%d]", path, i)
		name := strings.TrimSpace(e.Name)
		if reservedProviderNames[name] {
			return fmt.Errorf("%s: provider name %q is reserved for the built-in provider", where, name)
		}
		if seen[name] {
			return fmt.Errorf("%s: duplicate provider name %q", where, name)
		}
		// Validate here too, so a bad entry is reported against the file
		// it came from rather than its merged position in providers.list.
		if _, err := resolveEntry(e, where); err != nil {
			return err
		}
		seen[name] = true
		c.Providers.List = append(c.Providers.List, e)
	}
	return nil
}
