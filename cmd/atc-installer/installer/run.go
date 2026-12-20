package installer

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/yokecd/yoke/internal/xcrypto"
	"github.com/yokecd/yoke/pkg/flight"
	"github.com/yokecd/yoke/pkg/flight/wasi/k8s"
)

type Config struct {
	Labels                 map[string]string `json:"labels,omitempty"`
	Annotations            map[string]string `json:"annotations,omitempty"`
	Image                  string            `json:"image,omitzero" Description:"set the image you want to deploy"`
	Version                string            `json:"version,omitzero" Description:"version of the deployed image"`
	Port                   int               `json:"port,omitzero"`
	ServiceAccountName     string            `json:"serviceAccountName,omitzero"`
	ImagePullPolicy        corev1.PullPolicy `json:"imagePullPolicy,omitzero"`
	GenerateTLS            bool              `json:"generateTLS,omitzero" Description:"generate new tls certificates even if they already exist"`
	DockerConfigSecretName string            `json:"dockerConfigSecretName,omitzero" Description:"name of dockerconfig secret to allow atc to pull images from private registries"`
	LogFormat              string            `json:"logFormat,omitzero" Enum:"json,text"`
	Verbose                bool              `json:"verbose,omitzero" Description:"verbose logging"`
	Concurrency            int               `json:"concurrency,omitzero" Description:"number of workers to process reconciliation events. Defaults to GOMAXPROCS if unset"`
	CacheFS                string            `json:"cacheFS,omitzero" Description:"controls location to mount empty dir for wasm module fs cache. Defaults to /tmp if unset"`
	CacheLRUCapacity       int               `json:"cacheLRUCapacity,omitzero" Description:"sets the capacity of the lru module cache. If negative disables the cache."`
	ModuleAllowList        []string          `json:"moduleAllowList,omitzero" Description:"list of patterns that define the module allow-list. If empty all modules are allowed."`
	ModuleVerificationKeys []string          `json:"moduleVerificationKeys,omitzero" Description:"list of public keys uses to verify modules. Allowlist takes precedence."`
	DisableCustomReadiness bool              `json:"disableCustomReadiness" Description:"omit loading custom readiness definition from in-cluster configmaps."`
}

func Run(cfg Config) (flight.Stages, error) {
	account, binding := func() (*corev1.ServiceAccount, *rbacv1.ClusterRoleBinding) {
		if cfg.ServiceAccountName != "" {
			return nil, nil
		}
		account := &corev1.ServiceAccount{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ServiceAccount",
				APIVersion: "v1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-atc-service-account", flight.Release()),
				Namespace: flight.Namespace(),
			},
		}

		binding := &rbacv1.ClusterRoleBinding{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ClusterRoleBinding",
				APIVersion: rbacv1.SchemeGroupVersion.Identifier(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-atc-cluster-role-binding", flight.Release()),
				Namespace: flight.Namespace(),
			},
			Subjects: []rbacv1.Subject{
				{
					Kind:      account.Kind,
					Name:      account.Name,
					Namespace: account.Namespace,
				},
			},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "cluster-admin",
			},
		}

		return account, binding
	}()

	selector := map[string]string{
		"yoke.cd/app": "atc",
	}

	labels := map[string]string{}
	maps.Copy(labels, cfg.Labels)

	maps.Copy(labels, selector)

	svc := &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Service",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      flight.Release() + "-atc",
			Namespace: flight.Namespace(),
		},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports: []corev1.ServicePort{
				{
					Protocol:   corev1.ProtocolTCP,
					Port:       80,
					TargetPort: intstr.FromInt(cfg.Port),
				},
			},
		},
	}

	const (
		keyRootCA     = "ca.crt"
		keyServerCert = "server.crt"
		keyServerKey  = "server.key"
	)

	tls, err := func() (*TLS, error) {
		if cfg.GenerateTLS {
			return NewTLS(svc)
		}
		secret, err := k8s.Lookup[corev1.Secret](k8s.ResourceIdentifier{
			Name:       flight.Release() + "-tls",
			Namespace:  flight.Namespace(),
			Kind:       "Secret",
			ApiVersion: "v1",
		})
		if err != nil {
			if !k8s.IsErrNotFound(err) && !errors.Is(err, k8s.ErrorClusterAccessNotGranted) {
				return nil, fmt.Errorf("failed to lookup tls secret: %T: %v", err, err)
			}
			if errors.Is(err, k8s.ErrorClusterAccessNotGranted) {
				fmt.Fprintln(os.Stderr, "Cluster-access not granted: enable cluster-access to reuse existing TLS certificates.")
			}
		}
		if secret != nil {
			return &TLS{
				RootCA:     secret.Data[keyRootCA],
				ServerCert: secret.Data[keyServerCert],
				ServerKey:  secret.Data[keyServerKey],
			}, nil
		}
		return NewTLS(svc)
	}()
	if err != nil {
		return nil, err
	}

	tlsSecret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      flight.Release() + "-tls",
			Namespace: flight.Namespace(),
		},
		Data: map[string][]byte{
			keyRootCA:     tls.RootCA,
			keyServerCert: tls.ServerCert,
			keyServerKey:  tls.ServerKey,
		},
	}

	labels["yoke.cd/dependency-hash"] = func() string {
		hash := sha1.New()
		for _, key := range slices.Sorted(maps.Keys(tlsSecret.Data)) {
			hash.Write(tlsSecret.Data[key])
		}
		return hex.EncodeToString(hash.Sum(nil))
	}()

	cfg.CacheFS = cmp.Or(cfg.CacheFS, "/tmp")

	environment := []corev1.EnvVar{
		{Name: "PORT", Value: strconv.Itoa(cfg.Port)},
		{Name: "TLS_CA_CERT", Value: "/conf/tls/ca.crt"},
		{Name: "TLS_SERVER_CERT", Value: "/conf/tls/server.crt"},
		{Name: "TLS_SERVER_KEY", Value: "/conf/tls/server.key"},
		{Name: "SVC_NAME", Value: svc.Name},
		{Name: "SVC_NAMESPACE", Value: svc.Namespace},
		{Name: "SVC_PORT", Value: strconv.Itoa(int(svc.Spec.Ports[0].Port))},
		{Name: "DOCKER_CONFIG_SECRET_NAME", Value: cfg.DockerConfigSecretName},
		{Name: "LOG_FORMAT", Value: cfg.LogFormat},
		{Name: "VERBOSE", Value: strconv.FormatBool(cfg.Verbose)},
		{Name: "CACHE_FS", Value: cfg.CacheFS},
		{Name: "DISABLE_CUSTOM_READINESS", Value: strconv.FormatBool(cfg.DisableCustomReadiness)},
	}

	if capacity := cfg.CacheLRUCapacity; capacity != 0 {
		environment = append(environment, corev1.EnvVar{
			Name:  "CACHE_LRU_CAPACITY",
			Value: strconv.Itoa(capacity),
		})
	}

	if len(cfg.ModuleAllowList) > 0 {
		environment = append(environment, corev1.EnvVar{
			Name:  "MODULE_ALLOW_LIST",
			Value: strings.Join(cfg.ModuleAllowList, ","),
		})
	}

	if cfg.Concurrency > 0 {
		environment = append(environment, corev1.EnvVar{Name: "CONCURRENCY", Value: strconv.Itoa(cfg.Concurrency)})
	}

	tlsVolume := corev1.Volume{
		Name: "tls-secrets",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: tlsSecret.GetName()},
		},
	}

	cacheFSVolume := corev1.Volume{
		Name: "wasm-cache",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}

	deployment := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Deployment",
			APIVersion: appsv1.SchemeGroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      flight.Release() + "-atc",
			Namespace: flight.Namespace(),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{
				MatchLabels: selector,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: cfg.Annotations,
				},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{
						tlsVolume,
						cacheFSVolume,
					},
					ServiceAccountName: func() string {
						if cfg.ServiceAccountName != "" {
							return cfg.ServiceAccountName
						}
						return account.Name
					}(),
					Containers: []corev1.Container{
						{
							Name:            "yokecd-atc",
							Image:           cmp.Or(cfg.Image, "ghcr.io/yokecd/atc") + ":" + cfg.Version,
							ImagePullPolicy: cmp.Or(cfg.ImagePullPolicy, corev1.PullIfNotPresent),
							Env:             environment,
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      tlsVolume.Name,
									ReadOnly:  true,
									MountPath: "/conf/tls",
								},
								{
									Name:      cacheFSVolume.Name,
									MountPath: cfg.CacheFS,
								},
							},
							Ports: []corev1.ContainerPort{
								{
									ContainerPort: int32(cfg.Port),
								},
							},
							LivenessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/live",
										Port:   intstr.FromInt(cfg.Port),
										Scheme: corev1.URISchemeHTTPS,
									},
								},
								TimeoutSeconds: 5,
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/ready",
										Port:   intstr.FromInt(cfg.Port),
										Scheme: corev1.URISchemeHTTPS,
									},
								},
								TimeoutSeconds: 5,
							},
						},
					},
				},
			},
			Strategy: appsv1.DeploymentStrategy{Type: "Recreate"},
		},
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
		return nil, err
	}

	if keySecret != nil {
		var (
			volume = corev1.Volume{
				Name:         "module-verification-keys",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: keySecret.Name}},
			}
			mount = corev1.VolumeMount{
				Name:      volume.Name,
				MountPath: "/var/run/atc/keys",
				ReadOnly:  true,
			}
			path = path.Join(mount.MountPath, "keys.json")
		)

		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, volume)
		deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(deployment.Spec.Template.Spec.Containers[0].VolumeMounts, mount)
		deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "MODULE_VERIFICATION_KEYS_PATH",
			Value: path,
		})
	}

	return flight.Stages{
		{
			svc,
			tlsSecret,
			account,
			binding,
			keySecret,
		},
		{
			// By moving the deployment deletion into a later stage, this means we will also delete it first
			// before deleting other items such as the account and cluster binding.
			// This allows us to clean up resources managed by the atc deployment such as any validationWebhookConfigurations.
			deployment,
		},
	}, nil
}
