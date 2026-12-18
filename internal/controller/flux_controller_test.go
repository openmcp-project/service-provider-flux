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
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	apiv1alpha1 "github.com/openmcp-project/service-provider-flux/api/v1alpha1"
	"github.com/openmcp-project/service-provider-flux/pkg/flux"
)

func TestResultsToResources(t *testing.T) {
	tests := []struct {
		name              string
		results           []flux.Result
		wantCount         int
		wantContainsError bool
	}{
		{
			name:              "empty results",
			results:           []flux.Result{},
			wantCount:         0,
			wantContainsError: false,
		},
		{
			name: "single result without error",
			results: []flux.Result{
				fakeResult(apiv1alpha1.Ready, controllerutil.OperationResultCreated, flux.PlatformCluster, nil),
			},
			wantCount:         1,
			wantContainsError: false,
		},
		{
			name: "multiple results without errors",
			results: []flux.Result{
				fakeResult(apiv1alpha1.Ready, controllerutil.OperationResultCreated, flux.PlatformCluster, nil),
				fakeResult(apiv1alpha1.Progressing, controllerutil.OperationResultUpdated, flux.ManagedControlPlane, nil),
			},
			wantCount:         2,
			wantContainsError: false,
		},
		{
			name: "results with error",
			results: []flux.Result{
				fakeResult(apiv1alpha1.Ready, controllerutil.OperationResultCreated, flux.PlatformCluster, nil),
				fakeResult(apiv1alpha1.Failed, controllerutil.OperationResultNone, flux.ManagedControlPlane, errors.New("test error")),
			},
			wantCount:         2,
			wantContainsError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resources, containsError, _ := resultsToResources(context.Background(), tt.results)
			assert.Len(t, resources, tt.wantCount)
			assert.Equal(t, tt.wantContainsError, containsError)
		})
	}
}

func TestAllResourcesReady(t *testing.T) {
	tests := []struct {
		name      string
		resources []apiv1alpha1.ManagedResource
		want      bool
	}{
		{
			name:      "empty resources",
			resources: []apiv1alpha1.ManagedResource{},
			want:      true,
		},
		{
			name: "all ready",
			resources: []apiv1alpha1.ManagedResource{
				{Phase: apiv1alpha1.Ready},
				{Phase: apiv1alpha1.Ready},
			},
			want: true,
		},
		{
			name: "one not ready",
			resources: []apiv1alpha1.ManagedResource{
				{Phase: apiv1alpha1.Ready},
				{Phase: apiv1alpha1.Progressing},
			},
			want: false,
		},
		{
			name: "all not ready",
			resources: []apiv1alpha1.ManagedResource{
				{Phase: apiv1alpha1.Pending},
				{Phase: apiv1alpha1.Progressing},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allResourcesReady(tt.resources)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadinessResult(t *testing.T) {
	tests := []struct {
		name             string
		resources        []apiv1alpha1.ManagedResource
		working          bool
		wantRequeueAfter time.Duration
		wantReason       string
	}{
		{
			name:      "all ready",
			resources: fluxResources(apiv1alpha1.Ready, apiv1alpha1.Ready),
		},
		{
			name:             "one pending while Flux works",
			resources:        fluxResources(apiv1alpha1.Ready, apiv1alpha1.Pending),
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			// The HelmRelease failed on its current generation without stalling: back off.
			name:             "one pending after a failure backs off",
			resources:        fluxResources(apiv1alpha1.Ready, apiv1alpha1.Pending),
			working:          false,
			wantRequeueAfter: failedCheckInterval,
		},
		{
			name:       "HelmRelease stalled",
			resources:  fluxResources(apiv1alpha1.Ready, apiv1alpha1.Failed),
			wantReason: "Stalled",
		},
		{
			name:             "HelmRelease stalled while the OCIRepository is pending",
			resources:        fluxResources(apiv1alpha1.Pending, apiv1alpha1.Failed),
			working:          true,
			wantRequeueAfter: progressCheckInterval,
			wantReason:       "Reconciling",
		},
		{
			name:       "OCIRepository stalled while the HelmRelease is pending",
			resources:  fluxResources(apiv1alpha1.Failed, apiv1alpha1.Pending),
			wantReason: "Stalled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &apiv1alpha1.Flux{}
			serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
			res := readinessResult(obj, tt.resources, tt.working)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			if tt.wantReason != "" {
				cond := apimeta.FindStatusCondition(obj.Status.Conditions, serviceprovider.ServiceProviderConditionReady)
				require.NotNil(t, cond)
				assert.Equal(t, tt.wantReason, cond.Reason)
			}
		})
	}
}

// fluxResources returns the managed OCIRepository and HelmRelease with the given phases.
func fluxResources(ociPhase, hrPhase apiv1alpha1.InstancePhase) []apiv1alpha1.ManagedResource {
	return []apiv1alpha1.ManagedResource{
		{TypedObjectReference: corev1.TypedObjectReference{Kind: "OCIRepository"}, Phase: ociPhase},
		{TypedObjectReference: corev1.TypedObjectReference{Kind: "HelmRelease"}, Phase: hrPhase},
	}
}

func TestNilIfEmptyString(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  *string
	}{
		{
			name:  "empty string",
			input: "",
			want:  nil,
		},
		{
			name:  "non-empty string",
			input: "test",
			want:  strPtr("test"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nilIfEmptyString(tt.input)
			if tt.want == nil {
				assert.Nil(t, got)
			} else {
				assert.Equal(t, *tt.want, *got)
			}
		})
	}
}

// Helper functions

func strPtr(s string) *string {
	return &s
}

// Fake implementations for testing

var _ flux.ManagedObject = fakeObject{}
var _ flux.ManagedCluster = fakeManagedCluster{}

type fakeObject struct {
	status flux.Status
}

func (f fakeObject) GetDeletionPolicy() flux.DeletionPolicy {
	return flux.Delete
}

func (f fakeObject) GetDependencies() []flux.ManagedObject {
	return nil
}

func (f fakeObject) GetObject() client.Object {
	u := &unstructured.Unstructured{}
	u.SetName("test")
	u.SetNamespace("test")
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "openmcp.cloud",
		Version: "v1alpha1",
		Kind:    "Test",
	})
	return u
}

func (f fakeObject) GetStatus(rl apiv1alpha1.ResourceLocation) flux.Status {
	return f.status
}

func (f fakeObject) Reconcile(ctx context.Context) error {
	return nil
}

type fakeManagedCluster struct {
	flux.ManagedCluster
	clusterType flux.ClusterType
}

func (f fakeManagedCluster) GetHostAndPort() (string, string) {
	return "localhost", "6443"
}

func (f fakeManagedCluster) GetClusterType() flux.ClusterType {
	return f.clusterType
}

func fakeResult(phase apiv1alpha1.InstancePhase, opResult controllerutil.OperationResult, clusterType flux.ClusterType, err error) flux.Result {
	return flux.Result{
		Object: fakeObject{
			status: flux.Status{
				Phase:    phase,
				Location: apiv1alpha1.ResourceLocation(clusterType),
			},
		},
		OperationResult: opResult,
		Cluster:         fakeManagedCluster{clusterType: clusterType},
		Error:           err,
	}
}

func Test_selectFluxVersion(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		requestedVersion string
		pc               *apiv1alpha1.ProviderConfig
		want             apiv1alpha1.FluxVersion
		wantErr          bool
	}{
		{
			name:             "version is available",
			requestedVersion: "v1",
			pc: &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.FluxVersion{{Version: "v1"}, {Version: "v2"}},
				},
			},
			want: apiv1alpha1.FluxVersion{
				Version: "v1",
			},
			wantErr: false,
		},
		{
			name:             "version is not available",
			requestedVersion: "v3",
			pc: &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.FluxVersion{{Version: "v1"}, {Version: "v2"}},
				},
			},
			want:    apiv1alpha1.FluxVersion{},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotErr := selectFluxVersion(tt.requestedVersion, tt.pc)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("selectFluxVersion() failed: %v", gotErr)
				}
				assert.Nil(t, ctrlerrors.IgnoreInvalidUserInput(gotErr))
				return
			}
			if tt.wantErr {
				t.Fatal("selectFluxVersion() succeeded unexpectedly")
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_updateStatusError(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		obj             *apiv1alpha1.Flux
		resourceErrors  bool
		err             error
		wantMessage     string
		wantIgnoreError bool
	}{
		{
			name:           "resource error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: true,
			err:            nil,
			wantMessage:    ErrManagedResources.Error(),
		},
		{
			name:           "secret cleanup error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: false,
			err:            flux.ErrSecretCleanup,
			wantMessage:    flux.ErrSecretCleanup.Error(),
		},
		{
			name:           "combined resource and secret cleanup error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: true,
			err:            flux.ErrSecretCleanup,
			wantMessage:    fmt.Sprintf("%s; %s", ErrManagedResources.Error(), flux.ErrSecretCleanup.Error()),
		},
		{
			name:           "configmap cleanup error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: false,
			err:            flux.ErrConfigMapCleanup,
			wantMessage:    flux.ErrConfigMapCleanup.Error(),
		},
		{
			name:           "combined resource and configmap cleanup error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: true,
			err:            flux.ErrConfigMapCleanup,
			wantMessage:    fmt.Sprintf("%s; %s", ErrManagedResources.Error(), flux.ErrConfigMapCleanup.Error()),
		},
		{
			name:           "resource error and no end-user error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: true,
			err:            errors.New("non-user-facing-error"),
			wantMessage:    ErrManagedResources.Error(),
		},
		{
			name:           "no end-user error",
			obj:            &apiv1alpha1.Flux{},
			resourceErrors: false,
			err:            errors.New("non-user-facing-error"),
			wantMessage:    "",
		},
		{
			name:            "ignore invalid user input",
			obj:             &apiv1alpha1.Flux{},
			resourceErrors:  true,
			err:             fmt.Errorf("test: %w", ctrlerrors.ErrInvalidUserInput),
			wantMessage:     ErrManagedResources.Error(),
			wantIgnoreError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErr := updateStatusError(tt.obj, tt.resourceErrors, tt.err)
			assert.Equal(t, tt.wantMessage, tt.obj.Status.Conditions[0].Message)
			if tt.wantIgnoreError {
				assert.Nil(t, gotErr)
				return
			}
			assert.Error(t, gotErr)
		})
	}
}

func TestCreateOrUpdate_RequeuesWhileProgressing(t *testing.T) {
	const (
		currentRevision  = "2.16.0@sha256:current"
		currentDigest    = "sha256:current"
		previousRevision = "2.15.0@sha256:previous"
		previousDigest   = "sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Succeeded"}}
	stalledConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "UpgradeFailed"},
		{Type: meta.StalledCondition, Status: metav1.ConditionTrue, Reason: "RetriesExceeded"},
	}
	// The condition sets below are what Flux leaves on the objects. A failure without stalling keeps
	// Reconciling=True; only Ready tells busy (Unknown) from failed (False).
	// helm-controller after an install failure with retries left.
	hrFailedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "boom"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	// helm-controller while it runs an upgrade.
	hrBusyConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: meta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason},
	}
	// source-controller after a failed fetch of a missing tag, and helm-controller waiting for that source.
	ociFetchFailedConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
		{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingWithRetryReason},
	}
	hrSourceNotReadyConditions := []metav1.Condition{
		{Type: meta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "SourceNotReady", Message: "source not ready"},
		{Type: meta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: meta.ProgressingReason, Message: "Fulfilling prerequisites"},
	}
	tests := []struct {
		name             string
		existing         bool
		ociConditions    []metav1.Condition
		ociRevision      string
		hrConditions     []metav1.Condition
		hrDigest         string
		wantRequeueAfter time.Duration
		wantPhase        string
	}{
		{
			// Flux hasn't reconciled the new HelmRelease yet, so the managed resources are not ready.
			name:             "new resources requeue",
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease ready for the previous chart requeues",
			existing:         true,
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     readyConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease stalled on the previous chart requeues",
			existing:         true,
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:          "HelmRelease stalled on the current chart doesn't requeue",
			existing:      true,
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  stalledConditions,
			hrDigest:      currentDigest,
			wantPhase:     serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease stalled while the OCIRepository is pending requeues",
			existing:         true,
			ociRevision:      previousRevision,
			hrConditions:     stalledConditions,
			hrDigest:         previousDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:          "OCIRepository stalled while the HelmRelease is pending doesn't requeue",
			existing:      true,
			ociConditions: stalledConditions,
			wantPhase:     serviceprovider.StatusPhaseProgressing,
		},
		{
			// Flux failed the current chart without stalling; polling every 10s won't fix it, so back off.
			name:             "HelmRelease failed on the current chart without stalling backs off",
			existing:         true,
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrFailedConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:             "HelmRelease upgrading the current chart requeues fast",
			existing:         true,
			ociConditions:    readyConditions,
			ociRevision:      currentRevision,
			hrConditions:     hrBusyConditions,
			hrDigest:         currentDigest,
			wantRequeueAfter: progressCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			// A typo'd chart version: the OCIRepository can't fetch the tag and the HelmRelease waits for it.
			name:             "missing chart tag backs off",
			existing:         true,
			ociConditions:    ociFetchFailedConditions,
			hrConditions:     hrSourceNotReadyConditions,
			wantRequeueAfter: failedCheckInterval,
			wantPhase:        serviceprovider.StatusPhaseProgressing,
		},
		{
			name:          "ready for the current chart doesn't requeue",
			existing:      true,
			ociConditions: readyConditions,
			ociRevision:   currentRevision,
			hrConditions:  readyConditions,
			hrDigest:      currentDigest,
			wantPhase:     serviceprovider.StatusPhaseReady,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, sourcev1.AddToScheme(scheme))
			require.NoError(t, helmv2.AddToScheme(scheme))
			restConfig := &rest.Config{Host: "https://cluster.example.com"}

			obj := &apiv1alpha1.Flux{
				ObjectMeta: metav1.ObjectMeta{Name: "flux", Namespace: "project-a--ws-b"},
				Spec:       apiv1alpha1.FluxSpec{Version: "v2.6.0"},
			}
			tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
			require.NoError(t, err)
			platformClient := fake.NewClientBuilder().WithScheme(scheme)
			if tt.existing {
				ociRepo := &sourcev1.OCIRepository{
					ObjectMeta: metav1.ObjectMeta{Name: flux.OCIRepositoryName, Namespace: tenantNamespace},
					Status:     sourcev1.OCIRepositoryStatus{Conditions: tt.ociConditions},
				}
				if tt.ociRevision != "" {
					ociRepo.Status.Artifact = &meta.Artifact{Revision: tt.ociRevision}
				}
				platformClient = platformClient.WithObjects(ociRepo, &helmv2.HelmRelease{
					ObjectMeta: metav1.ObjectMeta{Name: flux.HelmReleaseName, Namespace: tenantNamespace},
					Status:     helmv2.HelmReleaseStatus{Conditions: tt.hrConditions, LastAttemptedRevisionDigest: tt.hrDigest},
				})
			}
			platform := clusters.NewTestClusterFromClient("platform", platformClient.Build()).WithRESTConfig(restConfig)
			mcp := clusters.NewTestClusterFromClient("mcp", fake.NewClientBuilder().WithScheme(scheme).Build()).WithRESTConfig(restConfig)

			r := &FluxReconciler{PlatformCluster: platform, PodNamespace: "provider-system"}
			pc := &apiv1alpha1.ProviderConfig{
				Spec: apiv1alpha1.ProviderConfigSpec{
					Versions: []apiv1alpha1.FluxVersion{{Version: "v2.6.0", ChartVersion: "2.16.0", ChartURL: strPtr("oci://example.com/flux2")}},
				},
			}

			res, err := r.CreateOrUpdate(context.Background(), obj, pc, clusteraccess.ClusterContext{MCPCluster: mcp})
			require.NoError(t, err)
			assert.Equal(t, tt.wantRequeueAfter, res.RequeueAfter)
			assert.Equal(t, tt.wantPhase, obj.Status.Phase)
		})
	}
}
