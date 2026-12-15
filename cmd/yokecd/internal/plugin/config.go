package plugin

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"dario.cat/mergo"
	"github.com/tidwall/sjson"

	"github.com/davidmdm/conf"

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
	InputMap         map[string]string
	InputFiles       []string
	Refs             map[string]Ref
	Args             []string
	ResourceMatchers []string
	ClusterAccess    bool
	MaxMemoryMib     uint32
	Timeout          time.Duration
	Checksum         string
	Insecure         bool
}

type CmpParam struct {
	Name   string          `json:"name"`
	String string          `json:"string"`
	Array  []string        `json:"array"`
	Map    json.RawMessage `json:"map"`
}

var _ encoding.TextUnmarshaler = new(Parameters)

func (parameters *Parameters) UnmarshalText(data []byte) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("invalid config: %w", err)
		}
	}()

	var elems []CmpParam
	if err := yaml.NewYAMLToJSONDecoder(bytes.NewReader(data)).Decode(&elems); err != nil {
		return err
	}

	build, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "build" })

	if build.String != "" {
		parameters.Build, err = strconv.ParseBool(build.String)
		if err != nil {
			return fmt.Errorf("parsing parameter build: %w", err)
		}
	}

	wasm, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "wasm" })
	parameters.Wasm = strings.TrimLeft(wasm.String, "/")

	if parameters.Wasm == "" && !parameters.Build {
		return fmt.Errorf("wasm parameter must be provided or build enabled")
	}

	if parameters.Wasm != "" && parameters.Build {
		return fmt.Errorf("wasm asset cannot be present and build enabled")
	}

	input, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "input" })

	parameters.Input = input.String

	if len(input.Map) > 0 {
		if err := json.Unmarshal(input.Map, &parameters.InputMap); err != nil {
			return fmt.Errorf("failed to unmarshal into inputMap: %w", err)
		}
	}

	inputFiles, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "inputFiles" })
	parameters.InputFiles = inputFiles.Array

	args, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "args" })
	parameters.Args = args.Array

	refs, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "refs" })

	if refs.Map != nil {
		if err := json.Unmarshal(refs.Map, &parameters.Refs); err != nil {
			return err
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
		return fmt.Errorf("failed to parse parameter maxMemoryMib: %w", err)
	}

	parameters.Timeout, err = func() (time.Duration, error) {
		param, ok := internal.Find(elems, func(param CmpParam) bool { return param.Name == "timeout" })
		if !ok {
			return 0, nil
		}
		return time.ParseDuration(param.String)
	}()
	if err != nil {
		return fmt.Errorf("failed to parse parameter timeout: %w", err)
	}

	parameters.Checksum = func() string {
		param, _ := internal.Find(elems, func(param CmpParam) bool {
			return param.Name == "checksum"
		})
		return param.String
	}()

	insecure, _ := internal.Find(elems, func(param CmpParam) bool { return param.Name == "insecure" })
	parameters.Insecure, _ = strconv.ParseBool(insecure.String)

	return nil
}

func (parameters Parameters) GetInput(readFile func(string) ([]byte, error)) (string, error) {
	if input := parameters.Input; input != "" {
		return input, nil
	}

	if len(parameters.InputFiles) == 0 && len(parameters.InputMap) == 0 {
		return "", nil
	}

	result, err := func() ([]byte, error) {
		result := map[string]any{}
		for _, filePath := range parameters.InputFiles {
			data, err := readFile(filePath)
			if err != nil {
				return nil, fmt.Errorf("could not read file '%v': %w", filePath, err)
			}
			var out map[string]any
			if err := yaml.Unmarshal(data, &out); err != nil {
				return nil, fmt.Errorf("could not parse YAML or JSON file '%v': %v", filePath, err)
			}
			if err := mergo.Merge(&result, out, mergo.WithOverride); err != nil {
				return nil, fmt.Errorf("could not merge input files: %v", err)
			}
		}
		return json.Marshal(result)
	}()
	if err != nil {
		return "", fmt.Errorf("failed to get input from files: %w", err)
	}

	for key, value := range parameters.InputMap {
		var val any
		if err := yaml.Unmarshal([]byte(value), &val); err != nil {
			return "", fmt.Errorf("could not parse the input map entry %v=%v: %w", key, value, err)
		}
		result, err = sjson.SetBytes(result, key, val)
		if err != nil {
			return "", fmt.Errorf("could not set input map entry %v=%v: %v", key, value, err)
		}
	}

	return string(result), nil
}

type ArgoApp struct {
	Name      string
	Namespace string
}

type Config struct {
	Application ArgoApp
	Parameters  Parameters
	Namespace   string
	Env         map[string]string
}

func ConfigFromMap(env map[string]string) (cfg Config, err error) {
	environ := conf.MakeParser(func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	})

	cfg.Env = map[string]string{}

	for key, value := range env {
		key, ok := strings.CutPrefix(key, "ARGOCD_ENV_")
		if !ok {
			continue
		}
		cfg.Env[key] = value
	}

	environ.Var(&cfg.Namespace, "ARGOCD_NAMESPACE", conf.Default("default"))
	environ.Var(&cfg.Application.Name, "ARGOCD_APP_NAME", conf.Required[string](true))
	environ.Var(&cfg.Application.Namespace, "ARGOCD_APP_NAMESPACE", conf.Required[string](true))
	environ.Var(&cfg.Parameters, "ARGOCD_APP_PARAMETERS", conf.Required[Parameters](true))

	if err := environ.Parse(); err != nil {
		return Config{}, fmt.Errorf("failed to parse: %w", err)
	}

	return cfg, nil
}
