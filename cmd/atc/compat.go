package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/pkg/apis/v1alpha1"
)

type ReleaseNameUpdater k8s.Client

func (nameUpdater *ReleaseNameUpdater) Update(ctx context.Context) error {
	airways, err := (*k8s.Client)(nameUpdater).AirwayIntf().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list airways: %w", err)
	}

	for _, airway := range airways {
		if err := nameUpdater.updateAirway(ctx, airway); err != nil {
			return fmt.Errorf("failed to update airway %q: %w", airway.Name, err)
		}
	}

	return nil
}

func (nameUpdater *ReleaseNameUpdater) updateAirway(ctx context.Context, airway *v1alpha1.Airway) error {
	instanceIntf := func() dynamic.ResourceInterface {
		version, _ := internal.Find(airway.Spec.Template.Versions, func(version apiextensionsv1.CustomResourceDefinitionVersion) bool {
			return version.Storage
		})
		intf := nameUpdater.Dynamic.Resource(schema.GroupVersionResource{
			Group:    airway.Spec.Template.Group,
			Version:  version.Name,
			Resource: airway.Spec.Template.Names.Plural,
		})
		if airway.Spec.Template.Scope == apiextensionsv1.ClusterScoped {
			return intf
		}
		return intf.Namespace(metav1.NamespaceAll)
	}()

	instances, err := instanceIntf.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list instances: %w", err)
	}

	for _, instance := range instances.Items {
		if err := nameUpdater.updateInstance(ctx, &instance); err != nil {
			return fmt.Errorf("failed to update instance: %q: %w", internal.ResourceRef(&instance), err)
		}
	}

	return nil
}

func (nameUpdater *ReleaseNameUpdater) updateInstance(ctx context.Context, instance *unstructured.Unstructured) error {
	secretIntf := nameUpdater.Clientset.CoreV1().Secrets(cmp.Or(instance.GetNamespace(), "default"))

	selector := metav1.FormatLabelSelector(
		&metav1.LabelSelector{
			MatchLabels: map[string]string{
				internal.LabelKind:    "revision",
				internal.LabelRelease: internal.SHA1HexFromString(deprecatedReleaseName(instance)),
			},
		},
	)

	revisions, err := secretIntf.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return fmt.Errorf("failed to list revision secrets: %w", err)
	}

	ref := internal.ResourceRef(instance)

	mergePatch, err := json.Marshal(map[string]any{
		"labels":      map[string]string{internal.LabelRelease: internal.SHA1HexFromString(ref)},
		"annotations": map[string]string{internal.AnnotationReleaseName: ref},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal merge patch: %w", err)
	}

	for _, revision := range revisions.Items {
		if _, err := secretIntf.Patch(ctx, revision.Name, types.MergePatchType, mergePatch, metav1.PatchOptions{FieldManager: "yoke"}); err != nil {
			return fmt.Errorf("failed to update revision metadata on %q: %w", revision.Name, err)
		}
	}

	return nil
}

func deprecatedReleaseName(resource *unstructured.Unstructured) string {
	gvk := resource.GroupVersionKind()
	elems := []string{
		gvk.Group,
		gvk.Kind,
	}

	if ns := resource.GetNamespace(); ns != "" {
		elems = append(elems, ns)
	}

	elems = append(elems, resource.GetName())

	return strings.Join(elems, ".")
}
