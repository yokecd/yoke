package main

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	jyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"

	"github.com/yokecd/yoke/cmd/yokecd-installer/argocd"
	"github.com/yokecd/yoke/internal/xcrypto"
	"github.com/yokecd/yoke/pkg/flight"
	"github.com/yokecd/yoke/pkg/openapi"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type YokeCD struct {
	Resources        corev1.ResourceRequirements `json:"resources,omitzero"`
	CacheFS          string                      `json:"cacheFS,omitzero"`
	CacheLRUCapacity int                         `json:"CacheLRUCapacity,omitzero"`
	// raw env passthrough instead of one field per knob; promote a knob to a typed field if it needs validation.
	Env []corev1.EnvVar `json:"env,omitzero" Description:"extra environment for the yokecd container, e.g. GOMEMLIMIT"`
}

type Values struct {
	Image                  string         `json:"image,omitzero" Description:"yokecd image"`
	Version                string         `json:"version,omitzero" Description:"yokecd image version"`
	YokeCD                 YokeCD         `json:"yokecd,omitzero"`
	DockerAuthSecretName   string         `json:"dockerAuthSecretName,omitzero" Description:"dockerconfig secret for pulling wasm modules from private oci registries"`
	ArgoCD                 map[string]any `json:"argocd,omitzero" Description:"arguments passed to ArgoCD helm chart"`
	ModuleAllowList        []string       `json:"moduleAllowList,omitzero" Description:"list of patterns that define the module allow-list. If empty all modules are allowed."`
	ModuleVerificationKeys []string       `json:"moduleVerificationKeys,omitzero" Description:"list of public keys uses to verify modules. Allowlist takes precedence."`
}

func run() error {
	schema := flag.Bool("schema", false, "show input schema")
	flag.Parse()

	if *schema {
		return encodeAsYaml(os.Stdout, openapi.SchemaFor[Values]())
	}

	cfg := Values{
		Image:   "ghcr.io/yokecd/yokecd",
		Version: "latest",
	}

	if err := jyaml.NewYAMLToJSONDecoder(os.Stdin).Decode(&cfg); err != nil && err != io.EOF {
		return fmt.Errorf("failed to decode values: %w", err)
	}

	resources, deployment, err := func() (flight.Resources, *appsv1.Deployment, error) {
		resources, err := argocd.RenderChart(flight.Release(), flight.Namespace(), cfg.ArgoCD)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to render argocd chart: %w", err)
		}

		repoServer, i := func() (*unstructured.Unstructured, int) {
			repoServerName := "argocd-repo-server"
			if flight.Release() != "argocd" {
				repoServerName = flight.Release() + "-" + repoServerName
			}
			for i, resource := range resources {
				if resource.GetName() == repoServerName && resource.GetKind() == "Deployment" {
					return resource, i
				}
			}
			return nil, -1
		}()
		if i == -1 {
			return nil, nil, fmt.Errorf("cannot patch argocd: failed to find argocd-repo-server deployment")
		}

		var deployment appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(repoServer.UnstructuredContent(), &deployment); err != nil {
			return nil, nil, fmt.Errorf("failed to convert argocd-repo-server to typed deployment: %w", err)
		}

		var result flight.Resources
		for _, resource := range slices.Delete(resources, i, i+1) {
			result = append(result, resource)
		}

		result = append(result, &deployment)

		return result, &deployment, nil
	}()
	if err != nil {
		return err
	}

	cacheFS := path.Clean(cmp.Or(cfg.YokeCD.CacheFS, "/tmp"))

	// One process serves the CMP socket for repo-server, plus /health and /memstats on the same socket.
	yokecd := corev1.Container{
		Name:            "yokecd",
		Command:         []string{"yokecd"},
		Image:           cfg.Image + ":" + cfg.Version,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Resources:       cfg.YokeCD.Resources,
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: new(true),
			RunAsUser:    ptr.To[int64](999),
		},
		Env: func() []corev1.EnvVar {
			result := []corev1.EnvVar{
				{Name: "ARGOCD_NAMESPACE", Value: cmp.Or(deployment.Namespace, flight.Namespace())},
				{Name: "YOKECD_CACHE_FS", Value: cacheFS},
			}
			if capacity := cfg.YokeCD.CacheLRUCapacity; capacity != 0 {
				result = append(result, corev1.EnvVar{Name: "YOKECD_CACHE_LRU_CAPACITY", Value: strconv.Itoa(capacity)})
			}
			if len(cfg.ModuleAllowList) > 0 {
				result = append(result, corev1.EnvVar{Name: "MODULE_ALLOW_LIST", Value: strings.Join(cfg.ModuleAllowList, ",")})
			}
			return result
		}(),
		LivenessProbe: &corev1.Probe{
			PeriodSeconds:  10,
			TimeoutSeconds: 2,
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{
						"curl", "--fail", "--silent",
						"--unix-socket", "/home/argocd/cmp-server/plugins/yokecd.sock",
						"http://localhost/health",
					},
				},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				// Scratch space: extracted repositories, built wasm and the go build and module caches.
				Name:      "cmp-tmp",
				MountPath: "/tmp",
			},
			{
				Name:      "plugins",
				MountPath: "/home/argocd/cmp-server/plugins",
			},
		},
	}

	volumes := []corev1.Volume{
		{
			Name: "cmp-tmp",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
	}

	if cacheFS != "/tmp" {
		// The module cache lives on its own volume unless it is configured to live in /tmp.
		yokecd.VolumeMounts = append(yokecd.VolumeMounts, corev1.VolumeMount{Name: "yokecd-cache", MountPath: cacheFS})
		volumes = append(volumes, corev1.Volume{
			Name: "yokecd-cache",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})
	}

	if cfg.DockerAuthSecretName != "" {
		yokecd.VolumeMounts = append(yokecd.VolumeMounts, corev1.VolumeMount{
			Name:      "docker-auth-secret",
			MountPath: "/docker/config.json",
			SubPath:   ".dockerconfigjson",
		})
		yokecd.Env = append(yokecd.Env, corev1.EnvVar{
			Name:  "DOCKER_CONFIG",
			Value: "/docker",
		})
		volumes = append(volumes, corev1.Volume{
			Name:         "docker-auth-secret",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: cfg.DockerAuthSecretName}},
		})
	}

	keySecret, err := func() (*corev1.Secret, error) {
		if len(cfg.ModuleVerificationKeys) == 0 {
			return nil, nil
		}
		data, err := json.Marshal(cfg.ModuleVerificationKeys)
		if err != nil {
			return nil, fmt.Errorf("could not marshal module verification keys: %w", err)
		}
		// Just validate that they are parseable.
		var keys xcrypto.PublicKeySet
		if err := json.Unmarshal(data, &keys); err != nil {
			return nil, fmt.Errorf("invalid module verification keys: %w", err)
		}

		return &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: flight.Release() + "-module-verification-keys"},
			Immutable:  new(true),
			Data:       map[string][]byte{"keys.json": data},
			Type:       corev1.SecretTypeOpaque,
		}, nil
	}()
	if err != nil {
		return err
	}

	resources = append(resources, keySecret)

	if keySecret != nil {
		var (
			volume = corev1.Volume{
				Name:         "module-verification-keys",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: keySecret.Name}},
			}
			mount = corev1.VolumeMount{
				Name:      volume.Name,
				MountPath: "/var/run/yokecd/keys",
				ReadOnly:  true,
			}
			path = path.Join(mount.MountPath, "keys.json")
		)

		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, volume)
		yokecd.VolumeMounts = append(yokecd.VolumeMounts, mount)
		yokecd.Env = append(yokecd.Env, corev1.EnvVar{Name: "MODULE_VERIFICATION_KEYS_PATH", Value: path})
	}

	managedEnv := make(map[string]struct{}, len(yokecd.Env))
	for _, env := range yokecd.Env {
		managedEnv[env.Name] = struct{}{}
	}
	for _, env := range cfg.YokeCD.Env {
		if _, reserved := managedEnv[env.Name]; reserved {
			return fmt.Errorf("yokecd.env cannot set installer-managed variable %q", env.Name)
		}
		yokecd.Env = append(yokecd.Env, env)
	}

	deployment.Spec.Template.Spec.Containers = append(deployment.Spec.Template.Spec.Containers, yokecd)
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, volumes...)

	return flight.JSONMarshalWrite(os.Stdout, resources)
}

func encodeAsYaml(dst io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	return yaml.NewEncoder(dst).Encode(obj)
}
