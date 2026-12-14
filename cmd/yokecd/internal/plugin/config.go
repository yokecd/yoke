package plugin

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"dario.cat/mergo"
	"github.com/tidwall/sjson"

	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/yokecd/yoke/internal"
)

type Ref struct {
	Secret    string `json:"secret"`
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
}

type Parameters struct {
	Build            bool
	Wasm             string
	Input            string
	Refs             map[string]Ref
	Args             []string
	ResourceMatchers []string
	ClusterAccess    bool
	MaxMemoryMib     uint32
	Timeout          time.Duration
	Checksum         string
	Insecure         bool
}

// structure of individual CMP parameters
type CmpParam struct {
	Name   string          `json:"name"`
	String string          `json:"string"`
	Array  []string        `json:"array"`
	Map    json.RawMessage `json:"map"`
}

var _ encoding.TextUnmarshaler = new(Parameters)

func (parameters *Parameters) UnmarshalText(data []byte) (err error) {
	*parameters, err = ParseParameters(data, os.ReadFile)
	return err
}

// ParseParameters parses ARGOCD_APP_PARAMETERS. readFile resolves `inputFiles` entries (relative to the app directory).
func ParseParameters(data []byte, readFile func(string) ([]byte, error)) (parameters Parameters, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("invalid config: %w", err)
		}
	}()

	var elems []CmpParam
	if err := yaml.NewYAMLToJSONDecoder(bytes.NewReader(data)).Decode(&elems); err != nil {
		return parameters, err
	}

	build, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "build" })

	if build.String != "" {
		parameters.Build, err = strconv.ParseBool(build.String)
		if err != nil {
			return parameters, fmt.Errorf("parsing parameter build: %w", err)
		}
	}

	wasm, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "wasm" })
	parameters.Wasm = strings.TrimLeft(wasm.String, "/")

	if parameters.Wasm == "" && !parameters.Build {
		return parameters, fmt.Errorf("wasm parameter must be provided or build enabled")
	}

	if parameters.Wasm != "" && parameters.Build {
		return parameters, fmt.Errorf("wasm asset cannot be present and build enabled")
	}

	input, err := parseInput(elems, readFile)
	if err != nil {
		return parameters, err
	}
	parameters.Input = input

	args, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "args" })
	parameters.Args = args.Array

	refs, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "refs" })

	if refs.Map != nil {
		if err := json.Unmarshal(refs.Map, &parameters.Refs); err != nil {
			return parameters, err
		}
	}

	resourceMatchers, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "resourceMatchers" })
	parameters.ResourceMatchers = resourceMatchers.Array

	clusterAccess, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "clusterAccess" })
	parameters.ClusterAccess, _ = strconv.ParseBool(clusterAccess.String)

	parameters.MaxMemoryMib, err = func() (uint32, error) {
		param, ok := internal.Find(elems, func(param CmpParam) bool { return param.Name == "maxMemoryMib" })
		if !ok {
			return 0, nil
		}
		maxMemoryMib, err := strconv.Atoi(param.String)
		if err != nil {
			return 0, err
		}
		if maxMemoryMib < 0 || maxMemoryMib > 4096 {
			return 0, nil
		}
		return uint32(maxMemoryMib), nil
	}()
	if err != nil {
		return parameters, fmt.Errorf("failed to parse parameter maxMemoryMib: %w", err)
	}

	parameters.Timeout, err = func() (time.Duration, error) {
		param, ok := internal.Find(elems, func(param CmpParam) bool { return param.Name == "timeout" })
		if !ok {
			return 0, nil
		}
		return time.ParseDuration(param.String)
	}()
	if err != nil {
		return parameters, fmt.Errorf("failed to parse parameter timeout: %w", err)
	}

	parameters.Checksum = func() string {
		param, _ := internal.Find(elems, func(param CmpParam) bool {
			return param.Name == "checksum"
		})
		return param.String
	}()

	insecure, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "insecure" })
	parameters.Insecure, _ = strconv.ParseBool(insecure.String)

	return parameters, nil
}

// parses `input` or `inputFiles` CMP parameters to compose the `Input` Flight param value
func parseInput(params []CmpParam, readFile func(string) ([]byte, error)) (string, error) {
	// value can be either `string` or `map`
	input, _ := internal.Find(params, func(p CmpParam) bool { return p.Name == "input" })

	if input.String != "" {
		// string `input` overrides other options
		return input.String, nil
	}

	var result map[string]any

	inputFiles, _ := internal.Find(params, func(p CmpParam) bool { return p.Name == "inputFiles" })

	for _, filePath := range inputFiles.Array {
		data, err := readFile(filePath)
		if err != nil {
			return "", fmt.Errorf("could not read file '%v': %v", filePath, err)
		}

		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)

		var out map[string]any
		if err := decoder.Decode(&out); err != nil {
			return "", fmt.Errorf("could not parse YAML or JSON file '%v': %v", filePath, err)
		}

		if err := mergo.Merge(&result, out, mergo.WithOverride); err != nil {
			return "", fmt.Errorf("could not merge input files: %v", err)
		}
	}

	if len(input.Map) > 0 {
		var inputMap map[string]string

		if err := json.Unmarshal(input.Map, &inputMap); err != nil {
			return "", fmt.Errorf("could not parse map input: %v", err)
		}

		// `sjson` operates on a string JSON, not `map[string]any`, so serialize first or provide empty JSON object so it can set any values at all
		resultStr := "{}"
		if len(result) > 0 {
			bytes, err := json.Marshal(result)
			if err != nil {
				return "", fmt.Errorf("could not encode input into JSON: %v", err)
			}
			resultStr = string(bytes)
		}

		for key, value := range inputMap {
			var (
				val any
				err error
			)
			if err = yaml.Unmarshal([]byte(value), &val); err != nil {
				return "", fmt.Errorf("could not parse the input map entry %v=%v: %v", key, value, err)
			}
			resultStr, err = sjson.Set(resultStr, key, val)
			if err != nil {
				return "", fmt.Errorf("could not set input map entry %v=%v: %v", key, value, err)
			}
		}

		// already serialized into JSON, return directly
		return resultStr, nil
	}

	if len(result) > 0 {
		bytes, err := json.Marshal(result)
		if err != nil {
			return "", fmt.Errorf("could not encode input into JSON: %v", err)
		}
		return string(bytes), nil
	}
	return "", nil
}

type ArgoApp struct {
	Name      string
	Namespace string
}

type Config struct {
	Application ArgoApp
	Flight      Parameters
	Namespace   string
	Env         map[string]string
}

// ConfigFromEnv builds the config from the process environment (CLI mode, invoked by argocd-cmp-server).
func ConfigFromEnv() (Config, error) {
	env := map[string]string{}
	for _, e := range os.Environ() {
		if k, v, ok := strings.Cut(e, "="); ok {
			env[k] = v
		}
	}
	return ConfigFromMap(env, os.ReadFile)
}

// ConfigFromMap builds the config from an explicit environment, without touching process-global state.
func ConfigFromMap(env map[string]string, readFile func(string) ([]byte, error)) (cfg Config, err error) {
	cfg.Env = map[string]string{}
	for k, v := range env {
		if name, ok := strings.CutPrefix(k, "ARGOCD_ENV_"); ok {
			cfg.Env[name] = v
		}
	}

	cfg.Namespace = cmp.Or(env["ARGOCD_NAMESPACE"], "default")

	for _, required := range []struct {
		dst *string
		key string
	}{
		{&cfg.Application.Name, "ARGOCD_APP_NAME"},
		{&cfg.Application.Namespace, "ARGOCD_APP_NAMESPACE"},
	} {
		if *required.dst = env[required.key]; *required.dst == "" {
			return cfg, fmt.Errorf("%s: required but not set", required.key)
		}
	}

	params, ok := env["ARGOCD_APP_PARAMETERS"]
	if !ok {
		return cfg, fmt.Errorf("ARGOCD_APP_PARAMETERS: required but not set")
	}
	if cfg.Flight, err = ParseParameters([]byte(params), readFile); err != nil {
		return cfg, fmt.Errorf("ARGOCD_APP_PARAMETERS: %w", err)
	}

	return cfg, nil
}
