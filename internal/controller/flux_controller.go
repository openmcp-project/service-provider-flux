/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	apiv1alpha1 "github.com/openmcp-project/service-provider-flux/api/v1alpha1"
	"github.com/openmcp-project/service-provider-flux/pkg/flux"
)

const (
	conditionReasonError = "ReconcileError"

	// progressCheckInterval is how long to wait before checking the managed resources again while Flux is
	// still working on them. Status changes of the managed resources don't trigger a reconcile. The runtime's
	// own requeue is ProviderConfig.PollInterval() today and becomes ~30m with openmcp-project/opencontrolplane-runtime#90.
	progressCheckInterval = 10 * time.Second

	// failedCheckInterval replaces progressCheckInterval once every not-ready managed resource has failed on its
	// current generation without stalling (Ready=False), e.g. a missing chart tag or a pull-secret error. Flux
	// keeps retrying those with backoff but can't fix them by itself, so polling every 10s only adds load.
	// 30s mirrors helm-controller's --requeue-dependency.
	failedCheckInterval = 30 * time.Second

	// ociRepositoryKind is the kind of the managed OCIRepository as it appears in the status resources.
	ociRepositoryKind = "OCIRepository"
)

// ErrManagedResources is an end-user facing error if errors are present inside Flux.Status.ManagedResources
var ErrManagedResources = errors.New("resources contain reconcile errors")

// FluxReconciler reconciles a Flux object
type FluxReconciler struct {
	// OnboardingCluster is the cluster where this controller watches Flux resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
}

// CreateOrUpdate is called on every add or update event
func (r *FluxReconciler) CreateOrUpdate(ctx context.Context, obj *apiv1alpha1.Flux, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
	mgr, err := r.createObjectManager(obj, pc, clusters)
	if err != nil {
		serviceprovider.StatusProgressing(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, err := mgr.Apply(ctx)
	managedResources, resultContainsErrors, working := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if allResourcesReady(managedResources) && err == nil {
		serviceprovider.StatusReady(obj)
	}
	if resultContainsErrors || err != nil {
		return ctrl.Result{}, updateStatusError(obj, resultContainsErrors, err)
	}
	return readinessResult(obj, managedResources, working), nil
}

// readinessResult returns when to check the managed resources again. It marks the Flux object as
// stalled if Flux has stopped retrying one of them and nothing else can still clear that. working reports
// whether Flux is still busy with any not-ready resource, as opposed to all of them having failed on their
// current generation.
func readinessResult(obj *apiv1alpha1.Flux, resources []apiv1alpha1.ManagedResource, working bool) ctrl.Result {
	switch {
	case allResourcesReady(resources):
		return ctrl.Result{}
	case anyResourceFailed(resources, ociRepositoryKind):
		// The HelmRelease installs from the OCIRepository, so the dependency runs source -> release.
		// A stalled source can't be cleared from downstream: a HelmRelease that is still pending is only
		// waiting on a dead source.
		serviceprovider.StatusProgressing(obj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	case anyResourceWaiting(resources):
		// A resource that is still pending can clear another one's failure, e.g. a new chart version from
		// the OCIRepository makes helm-controller retry a stalled HelmRelease. Poll quickly only while Flux
		// is busy with the current generation. A resource that failed without stalling waits for a fix or
		// for Flux's next retry, so back off.
		if working {
			return ctrl.Result{RequeueAfter: progressCheckInterval}
		}
		return ctrl.Result{RequeueAfter: failedCheckInterval}
	default:
		// Flux has stopped retrying, so polling won't change anything. A spec change of the Flux object
		// triggers a reconcile; otherwise the runtime's default requeue checks again.
		serviceprovider.StatusProgressing(obj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	}
}

// Delete is called on every delete event
func (r *FluxReconciler) Delete(ctx context.Context, obj *apiv1alpha1.Flux, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	serviceprovider.StatusTerminating(obj)
	mgr, err := r.createObjectManager(obj, pc, clusters)
	if err != nil {
		serviceprovider.StatusProgressing(obj, conditionReasonError, err.Error())
		return ctrl.Result{}, ctrlerrors.IgnoreInvalidUserInput(err)
	}
	results, err := mgr.Delete(ctx)
	managedResources, resultContainsErrors, _ := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if flux.AllDeleted(results) && err == nil {
		return ctrl.Result{}, nil
	}
	if resultContainsErrors || err != nil {
		return ctrl.Result{}, updateStatusError(obj, resultContainsErrors, err)
	}
	return ctrl.Result{
		RequeueAfter: time.Second * 5,
	}, nil
}

func updateStatusError(obj *apiv1alpha1.Flux, resourceErrors bool, err error) error {
	if resourceErrors {
		err = errors.Join(ErrManagedResources, err)
	}
	serviceprovider.StatusProgressing(obj, conditionReasonError, userErrorMessage(err))
	return ctrlerrors.IgnoreInvalidUserInput(err)
}

// userErrorMessage constructs an end-user facing error message.
// Only end-user errors are processed.
func userErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	errorMessages := []string{}
	if errors.Is(err, ErrManagedResources) {
		errorMessages = append(errorMessages, ErrManagedResources.Error())
	}
	if errors.Is(err, flux.ErrSecretCleanup) {
		errorMessages = append(errorMessages, flux.ErrSecretCleanup.Error())
	}
	if errors.Is(err, flux.ErrConfigMapCleanup) {
		errorMessages = append(errorMessages, flux.ErrConfigMapCleanup.Error())
	}
	return strings.Join(errorMessages, "; ")
}

func (r *FluxReconciler) createObjectManager(obj *apiv1alpha1.Flux, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (flux.Manager, error) {
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to determine tenant namespace for Flux deployment: %w", err)
	}

	// select requested version from provider config
	fluxVersion, err := selectFluxVersion(obj.Spec.Version, pc)
	if err != nil {
		return nil, err
	}

	// Extract helm values to determine namespace and image pull secrets
	helmValues, err := flux.ExtractHelmValues(fluxVersion.Values)
	if err != nil {
		return nil, fmt.Errorf("failed to extract helm values: %w", err)
	}

	// Create managed clusters
	platformCluster := flux.NewManagedCluster(r.PlatformCluster, r.PlatformCluster.RESTConfig(), tenantNamespace, flux.PlatformCluster)

	// Support namespace override from Helm values
	fluxNamespace := flux.DefaultFluxNamespace
	if helmValues.NamespaceOverride != "" {
		fluxNamespace = helmValues.NamespaceOverride
	}
	mcpCluster := flux.NewManagedCluster(clusters.MCPCluster, clusters.MCPCluster.RESTConfig(), fluxNamespace, flux.ManagedControlPlane)

	// Sync image pull secrets from platform cluster to MCP
	flux.ManagePullSecrets(mcpCluster, helmValues.ImagePullSecrets, flux.SecretCopyConfig{
		SourceClient:    r.PlatformCluster.Client(),
		SourceNamespace: r.PodNamespace,
		TargetNamespace: fluxNamespace,
	})

	// Sync chart pull secret within platform cluster from pod namespace to tenant namespace
	var prefixedChartPullSecret string
	if fluxVersion.ChartPullSecret != "" {
		prefixedChartPullSecret, err = flux.PrefixSecretName(fluxVersion.ChartPullSecret)
		if err != nil {
			return nil, fmt.Errorf("error generating secret name: %w", err)
		}
		flux.ManagePullSecrets(platformCluster, []corev1.LocalObjectReference{
			{Name: fluxVersion.ChartPullSecret},
		}, flux.SecretCopyConfig{
			SourceClient:    r.PlatformCluster.Client(),
			SourceNamespace: r.PodNamespace,
			TargetNamespace: tenantNamespace,
			TargetName:      prefixedChartPullSecret,
		})
	}

	if err = r.addProviderValues(&fluxVersion, pc, mcpCluster, fluxNamespace); err != nil {
		return nil, err
	}

	// Configure Flux resources (OCIRepository and HelmRelease)
	flux.ManageFluxResources(flux.ManageFluxResourcesParams{
		Cluster:             platformCluster,
		MCPNamespace:        fluxNamespace,
		ChartPullSecretName: prefixedChartPullSecret,
		Obj:                 obj,
		ProviderConfig:      pc,
		ClusterContext:      clusters,
		RequestedVersion:    fluxVersion,
	})

	// Create manager and add clusters
	mgr := flux.NewManager()
	mgr.AddCluster(mcpCluster)
	mgr.AddCluster(platformCluster)

	// create cleaners to remove orphaned pull secret copies
	platformCleaner := flux.NewSecretCleaner(platformCluster, tenantNamespace, []corev1.LocalObjectReference{
		{
			Name: prefixedChartPullSecret,
		},
	})
	controlPlaneSecretCleaner := flux.NewSecretCleaner(mcpCluster, fluxNamespace, helmValues.ImagePullSecrets)

	configMapsToKeep := []corev1.LocalObjectReference{}
	if pc.Spec.CABundleRef != nil {
		configMapsToKeep = append(configMapsToKeep, corev1.LocalObjectReference{Name: flux.CustomCABundleConfigMapName})
	}

	controlPlaneConfigMapCleaner := flux.NewConfigMapCleaner(mcpCluster, fluxNamespace, configMapsToKeep)

	mgr.AddCleaner(platformCleaner)
	mgr.AddCleaner(controlPlaneSecretCleaner)
	mgr.AddCleaner(controlPlaneConfigMapCleaner)

	return mgr, nil
}

// addProviderValues injects provider-managed additions into the Flux Helm values: an optional
// custom CA bundle (syncing the CA ConfigMap to the MCP) and the TUF_ROOT env default that lets
// source-controller run keyless cosign verification on its read-only root filesystem.
func (r *FluxReconciler) addProviderValues(fluxVersion *apiv1alpha1.FluxVersion, pc *apiv1alpha1.ProviderConfig, mcpCluster flux.ManagedCluster, fluxNamespace string) error {
	var err error
	if pc.Spec.CABundleRef != nil {
		// add custom ca volume, volumeMount and envVar to helm values
		fluxVersion.Values, err = flux.AddCAToHelmValues(fluxVersion.Values, pc.Spec.CABundleRef)
		if err != nil {
			return fmt.Errorf("failed to add ca volume to helm values: %w", err)
		}

		// Sync ca configmap from platform cluster to MCP
		flux.ManageCaConfigMap(mcpCluster, pc.Spec.CABundleRef.LocalObjectReference, flux.ConfigMapCopyConfig{
			SourceClient:    r.PlatformCluster.Client(),
			SourceNamespace: r.PodNamespace,
			TargetNamespace: fluxNamespace,
			TargetName:      flux.CustomCABundleConfigMapName,
		})
	}

	// Ensure source-controller can write the sigstore TUF cache under its read-only rootfs,
	// so keyless cosign verification of OCIRepositories works out of the box.
	fluxVersion.Values, err = flux.AddTUFRootToHelmValues(fluxVersion.Values)
	if err != nil {
		return fmt.Errorf("failed to add TUF_ROOT to helm values: %w", err)
	}

	return nil
}

func selectFluxVersion(requestedVersion string, pc *apiv1alpha1.ProviderConfig) (apiv1alpha1.FluxVersion, error) {
	for _, configVersion := range pc.Spec.Versions {
		if configVersion.Version == requestedVersion {
			return configVersion, nil
		}
	}
	return apiv1alpha1.FluxVersion{}, fmt.Errorf("%w: requested version (%s) is not available", ctrlerrors.ErrInvalidUserInput, requestedVersion)
}

// resultsToResources maps the manager's results to the managed-resource status entries. It also reports
// whether any result still contains a reconcile error, and whether Flux is still busy with any managed
// resource (working), which readinessResult uses to decide how fast to requeue.
func resultsToResources(ctx context.Context, results []flux.Result) ([]apiv1alpha1.ManagedResource, bool, bool) {
	l := log.FromContext(ctx)
	containsError := false
	working := false
	resources := make([]apiv1alpha1.ManagedResource, 0, len(results))
	for _, res := range results {
		obj := res.Object.GetObject()
		status := res.Object.GetStatus(apiv1alpha1.ResourceLocation(res.Cluster.GetClusterType()))
		resources = append(resources, apiv1alpha1.ManagedResource{
			TypedObjectReference: corev1.TypedObjectReference{
				Kind:      reflect.TypeOf(obj).Elem().Name(),
				Name:      obj.GetName(),
				Namespace: nilIfEmptyString(obj.GetNamespace()),
			},
			Phase:    status.Phase,
			Message:  status.Message,
			Location: status.Location,
		})
		if status.Working {
			working = true
		}
		if res.Error != nil {
			containsError = true
			l.Error(res.Error, "object reconcile failed", "objectID", flux.ObjectID(obj))
		}
	}
	return resources, containsError, working
}

func nilIfEmptyString(str string) *string {
	if str == "" {
		return nil
	}
	return ptr.To(str)
}

func allResourcesReady(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase != apiv1alpha1.Ready {
			return false
		}
	}
	return true
}

// anyResourceFailed reports whether a managed resource of the given kind has failed.
func anyResourceFailed(resources []apiv1alpha1.ManagedResource, kind string) bool {
	for _, res := range resources {
		if res.Kind == kind && res.Phase == apiv1alpha1.Failed {
			return true
		}
	}
	return false
}

// anyResourceWaiting reports whether a managed resource is neither ready nor failed.
func anyResourceWaiting(resources []apiv1alpha1.ManagedResource) bool {
	for _, res := range resources {
		if res.Phase != apiv1alpha1.Ready && res.Phase != apiv1alpha1.Failed {
			return true
		}
	}
	return false
}
