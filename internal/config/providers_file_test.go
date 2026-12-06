package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func writeProvidersFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "providers.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const mainWithList = `
providers:
  list:
    - {name: mistral, kind: openai, api_key: k, models: [{name: mistral-large}]}
`

const ollamaFile = `
list:
  - name: ollama
    kind: openai
    display_name: Ollama
    base_url: http://ollama.tas-shared.svc.cluster.local:11434/v1
    api_key: ollama
    models:
      - name: "qwen2.5:0.5b"
    pricing:
      # Self-hosted: tokens cost nothing per call. Declared, not unpriced.
      "qwen2.5:0.5b": {input_per_1k: 0, output_per_1k: 0}
`

// The file's entries are appended after the main file's list, and come out of
// ResolvedProviders as a normal priced named provider.
func TestProvidersFile_AppendsAndResolves(t *testing.T) {
	clearKeys(t)
	t.Setenv(ProvidersFileEnv, writeProvidersFile(t, ollamaFile))
	cfg, err := LoadConfig(writeYAML(t, mainWithList))
	if err != nil {
		t.Fatal(err)
	}
	rps, err := cfg.ResolvedProviders()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(rps), []string{"mistral", "ollama"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
	o := rps[1]
	if o.BaseURL != "http://ollama.tas-shared.svc.cluster.local:11434/v1" || o.APIKey != "ollama" || o.DisplayName != "Ollama" {
		t.Errorf("ollama = %+v", o)
	}
	if len(o.Models) != 1 || o.Models[0].Name != "qwen2.5:0.5b" || o.Models[0].Unpriced {
		t.Errorf("models = %+v (want qwen2.5:0.5b, priced)", o.Models)
	}
	if p, ok := o.Priced["qwen2.5:0.5b"]; !ok || p != [2]float64{0, 0} {
		t.Errorf("priced = %v (want explicit 0/0)", o.Priced)
	}
}

// Env-only deployment shape: no providers.list in the main file, legacy
// vendors from env keys, the file adds a third.
func TestProvidersFile_AlongsideLegacyEnvVendors(t *testing.T) {
	clearKeys(t)
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv(ProvidersFileEnv, writeProvidersFile(t, ollamaFile))
	cfg, err := LoadConfig("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rps, err := cfg.ResolvedProviders()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(rps), []string{"openai", "anthropic", "ollama"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
}

// PROVIDER_REQUEST_TIMEOUT applies to file entries too (the file is loaded
// before loadFromEnv).
func TestProvidersFile_TimeoutEnvApplies(t *testing.T) {
	clearKeys(t)
	t.Setenv("PROVIDER_REQUEST_TIMEOUT", "42s")
	t.Setenv(ProvidersFileEnv, writeProvidersFile(t, ollamaFile))
	cfg, err := LoadConfig(writeYAML(t, mainWithList))
	if err != nil {
		t.Fatal(err)
	}
	rps, _ := cfg.ResolvedProviders()
	for _, rp := range rps {
		if rp.Timeout.String() != "42s" {
			t.Errorf("%s timeout = %v", rp.Name, rp.Timeout)
		}
	}
}

func TestProvidersFile_EmptyIsFine(t *testing.T) {
	for name, body := range map[string]string{
		"empty list":       "list: []\n",
		"comments only":    "# nothing yet\n",
		"zero bytes":       "",
		"commented sample": "list: []\n# - name: ollama\n#   kind: openai\n",
	} {
		t.Run(name, func(t *testing.T) {
			clearKeys(t)
			t.Setenv(ProvidersFileEnv, writeProvidersFile(t, body))
			cfg, err := LoadConfig(writeYAML(t, mainWithList))
			if err != nil {
				t.Fatal(err)
			}
			if got := len(cfg.Providers.List); got != 1 {
				t.Errorf("list len = %d, want 1", got)
			}
		})
	}
}

func TestProvidersFile_Unset(t *testing.T) {
	clearKeys(t)
	t.Setenv(ProvidersFileEnv, "")
	cfg, err := LoadConfig(writeYAML(t, mainWithList))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(cfg.Providers.List); got != 1 {
		t.Errorf("list len = %d, want 1", got)
	}
}

func TestProvidersFile_MissingIsError(t *testing.T) {
	clearKeys(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	t.Setenv(ProvidersFileEnv, missing)
	_, err := LoadConfig(writeYAML(t, mainWithList))
	if err == nil || !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), ProvidersFileEnv) {
		t.Fatalf("err = %v, want it to name %s and the path", err, ProvidersFileEnv)
	}
}

func TestProvidersFile_Rejects(t *testing.T) {
	entry := func(name string) string {
		return "  - {name: " + name + ", kind: openai, api_key: k, models: [{name: m}]}\n"
	}
	cases := []struct {
		name, body, want string
	}{
		{"duplicate of main-file entry", "list:\n" + entry("mistral"), `list[0]: duplicate provider name "mistral"`},
		{"duplicate within file", "list:\n" + entry("a") + entry("a"), `list[1]: duplicate provider name "a"`},
		{"legacy openai", "list:\n" + entry("x") + entry("openai"), `list[1]: provider name "openai" is reserved`},
		{"legacy anthropic", "list:\n" + entry("anthropic"), `list[0]: provider name "anthropic" is reserved`},
		{"bad kind", "list:\n  - {name: x, kind: gemini, api_key: k, models: [{name: m}]}\n", `list[0] (x): unknown kind "gemini"`},
		{"no key", "list:\n  - {name: x, kind: openai, models: [{name: m}]}\n", `list[0] (x): api_key or api_key_env is required`},
		{"not a providers file", "providers:\n  list: []\n", "field providers not found"},
		{"general overlay", "list: []\nserver: {port: \"1\"}\n", "field server not found"},
		{"malformed", "list: [\n", "providers file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearKeys(t)
			p := writeProvidersFile(t, tc.body)
			t.Setenv(ProvidersFileEnv, p)
			_, err := LoadConfig(writeYAML(t, mainWithList))
			if err == nil {
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), p) {
				t.Errorf("err = %v, want it to name the file", err)
			}
		})
	}
}

// The shipped ConfigMap must load as-is, and its commented example must load
// once uncommented, so the documentation cannot rot into a startup error.
//
// Since #294 the shipped list is not empty: Ollama is live, declared free. The
// assertion used to read "added no providers", which #294 broke on main; it now
// pins what the manifest actually ships, so a change to the live list has to
// change this test with it.
func TestProvidersFile_K8sManifest(t *testing.T) {
	raw, err := os.ReadFile("../../k8s/configmap-providers.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	body, ok := cm.Data["providers.yaml"]
	if !ok {
		t.Fatal("ConfigMap has no providers.yaml key")
	}

	clearKeys(t)
	t.Setenv(ProvidersFileEnv, writeProvidersFile(t, body))
	cfg, err := LoadConfig(writeYAML(t, mainWithList))
	if err != nil {
		t.Fatalf("shipped manifest: %v", err)
	}
	shipped, _ := cfg.ResolvedProviders()
	if got, want := names(shipped), []string{"mistral", "ollama"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("shipped manifest providers = %v, want %v (mistral from the main config, ollama from the manifest)", got, want)
	}
	if p := shipped[1].Priced["qwen2.5:0.5b"]; p != [2]float64{0, 0} || shipped[1].Models[0].Unpriced {
		t.Errorf("shipped ollama pricing = %v, unpriced = %v; want declared free (0/0, priced)", p, shipped[1].Models[0].Unpriced)
	}

	// Uncomment the example block: from the "# list:" line to the first
	// blank-comment line after the pricing entry.
	var ex []string
	in := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "# list:" {
			in = true
		}
		if !in {
			continue
		}
		if trimmed == "#" {
			break
		}
		ex = append(ex, strings.TrimPrefix(trimmed, "# "))
	}
	if len(ex) == 0 {
		t.Fatal("no example found in the ConfigMap")
	}
	t.Setenv(ProvidersFileEnv, writeProvidersFile(t, strings.Join(ex, "\n")+"\n"))
	cfg, err = LoadConfig(writeYAML(t, mainWithList))
	if err != nil {
		t.Fatalf("example: %v\n%s", err, strings.Join(ex, "\n"))
	}
	rps, _ := cfg.ResolvedProviders()
	if got, want := names(rps), []string{"mistral", "ollama"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("example names = %v, want %v", got, want)
	}
	if p := rps[1].Priced["qwen2.5:0.5b"]; p != [2]float64{0, 0} || rps[1].Models[0].Unpriced {
		t.Errorf("example pricing = %v, unpriced = %v", p, rps[1].Models[0].Unpriced)
	}
}
