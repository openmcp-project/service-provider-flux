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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/extensibility-utils/pkg/objectmanager/flux/upgrade"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apiv1alpha1 "github.com/openmcp-project/service-provider-flux/api/v1alpha1"
	"github.com/openmcp-project/service-provider-flux/pkg/flux"
)

const (
	conditionReasonError = "ReconcileError"
	messageInternalError = "internal controller error"
)

var (
	// ErrManagedResources is an end-user facing error if errors are present inside Flux.Status.ManagedResources
	ErrManagedResources    = errors.New("resources contain reconcile errors")
	errUpgradeFluxInstance = errUpgradeFlux{}
)

type errUpgradeFlux struct{}

func (e errUpgradeFlux) Error() string {
	return "upgrade requires resource migration to proceed"
}

func (e errUpgradeFlux) Is(target error) bool {
	// treat as user input error
	return target == ctrlerrors.ErrInvalidUserInput
}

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
	// select requested version from provider config
	fluxVersion, err := selectFluxVersion(obj.Spec.Version, pc)
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	upgradeResult, err := r.upgradeGate(ctx, obj, clusters.MCPCluster.Client(), fluxVersion)
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	if upgradeResult != nil && !upgradeResult.Allowed {
		return ctrl.Result{}, updateStatusError(obj, errUpgradeFluxInstance)
	}
	mgr, err := r.createObjectManager(obj, pc, clusters, fluxVersion)
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	results, err := mgr.Apply(ctx)
	managedResources, resultContainsErrors := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resultContainsErrors {
		err = errors.Join(ErrManagedResources, err)
	}
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	if obj.Status.ObservedGeneration != obj.Generation {
		// exit early to prevent missing status transitions of managed resources
		serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}
	if allResourcesReady(managedResources) {
		obj.Status.Version = obj.Spec.Version
		serviceprovider.StatusReady(obj)
		return ctrl.Result{}, nil
	}
	serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
	return ctrl.Result{RequeueAfter: time.Second * 5}, nil
}

// Delete is called on every delete event
func (r *FluxReconciler) Delete(ctx context.Context, obj *apiv1alpha1.Flux, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	fluxVersion, err := selectFluxVersion(obj.Spec.Version, pc)
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	mgr, err := r.createObjectManager(obj, pc, clusters, fluxVersion)
	if err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	results, err := mgr.Delete(ctx)
	managedResources, resultContainsErrors := resultsToResources(ctx, results)
	obj.Status.Resources = managedResources
	if resultContainsErrors {
		err = errors.Join(ErrManagedResources, err)
	}
	if flux.AllDeleted(results) && err == nil {
		return ctrl.Result{}, nil
	}
	if resultContainsErrors || err != nil {
		return ctrl.Result{}, updateStatusError(obj, err)
	}
	serviceprovider.StatusTerminating(obj)
	return ctrl.Result{
		RequeueAfter: time.Second * 5,
	}, nil
}

func updateStatusError(obj *apiv1alpha1.Flux, err error) error {
	if obj.GetDeletionTimestamp().IsZero() {
		serviceprovider.StatusProgressing(obj, conditionReasonError, userErrorMessage(err))
	} else {
		serviceprovider.StatusTerminatingWithReason(obj, conditionReasonError, userErrorMessage(err))
	}
	if errors.Is(err, ctrlerrors.ErrInvalidUserInput) {
		statusPhaseFailed(obj, err.Error())
	}
	return ctrlerrors.IgnoreInvalidUserInput(err)
}

// userErrorMessage constructs an end-user facing error message.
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
	if len(errorMessages) == 0 {
		errorMessages = append(errorMessages, messageInternalError)
	}
	return strings.Join(errorMessages, "; ")
}

func (r *FluxReconciler) upgradeGate(ctx context.Context, obj *apiv1alpha1.Flux, controlPlaneClient client.Client, fluxVersion apiv1alpha1.FluxVersion) (*upgrade.Result, error) {
	if obj.Status.Version == "" || obj.Spec.Version == obj.Status.Version {
		// no upgrade; skip check and drop upgrade condition
		meta.RemoveStatusCondition(obj.GetConditions(), "UpgradeAllowed")
		return nil, nil
	}
	res, err := upgrade.Allowed(ctx, r.PlatformCluster.Client(), controlPlaneClient, types.NamespacedName{Name: fluxVersion.ChartPullSecret, Namespace: r.PodNamespace}, *fluxVersion.ChartURL, fluxVersion.ChartVersion)
	status := metav1.ConditionFalse
	if res.Allowed {
		status = metav1.ConditionTrue
	}
	reason := res.Reason
	message := res.Message
	if reason == "" {
		reason = "ReconcileError"
		message = "Internal upgrade error"
	}
	meta.SetStatusCondition(obj.GetConditions(), metav1.Condition{
		Type:               "UpgradeAllowed",
		Status:             status,
		ObservedGeneration: obj.GetGeneration(),
		Reason:             reason,
		Message:            message,
	})
	return &res, err
}

// statusPhaseFailed indicates errors that require user interaction
func statusPhaseFailed(obj *apiv1alpha1.Flux, message string) {
	meta.SetStatusCondition(obj.GetConditions(), metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: obj.GetGeneration(),
		Reason:             "BadRequest",
		Message:            message,
	})
	obj.SetObservedGeneration(obj.GetGeneration())
	obj.SetPhase("Failed")
}

func (r *FluxReconciler) createObjectManager(obj *apiv1alpha1.Flux, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext, fluxVersion apiv1alpha1.FluxVersion) (flux.Manager, error) {
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to determine tenant namespace for Flux deployment: %w", err)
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

func resultsToResources(ctx context.Context, results []flux.Result) ([]apiv1alpha1.ManagedResource, bool) {
	l := log.FromContext(ctx)
	containsError := false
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
		if res.Error != nil {
			containsError = true
			l.Error(res.Error, "object reconcile failed", "objectID", flux.ObjectID(obj))
		}
	}
	return resources, containsError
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
