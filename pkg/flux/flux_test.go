// Copyright 2025.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package flux

import (
	"context"
	"errors"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/controller-utils/pkg/clusters"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1alpha1 "github.com/openmcp-project/service-provider-flux/api/v1alpha1"
)

// TestFluxStatus tests the FluxStatus function
func TestFluxStatus(t *testing.T) {
	tests := []struct {
		name        string
		obj         client.Object
		rl          apiv1alpha1.ResourceLocation
		expected    apiv1alpha1.InstancePhase
		wantWorking bool
	}{
		{
			name: "ready HelmRelease",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Ready",
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Ready,
		},
		{
			name: "not ready HelmRelease",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Ready",
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Pending, // FluxStatus returns Pending when not ready
		},
		{
			name: "HelmRelease ready for an older generation",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test",
					Namespace:  "test-ns",
					Generation: 2,
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:               "Ready",
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
						},
					},
				},
			},
			rl:          apiv1alpha1.PlatformCluster,
			expected:    apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name: "stalled HelmRelease",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Ready",
							Status: metav1.ConditionFalse,
						},
						{
							Type:   "Stalled",
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Failed,
		},
		{
			name: "HelmRelease stalled for an older generation",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test",
					Namespace:  "test-ns",
					Generation: 2,
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:               "Ready",
							Status:             metav1.ConditionFalse,
							ObservedGeneration: 1,
						},
						{
							Type:               "Stalled",
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
						},
					},
				},
			},
			rl:          apiv1alpha1.PlatformCluster,
			expected:    apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			name: "terminating HelmRelease",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test",
					Namespace:         "test-ns",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
					Finalizers:        []string{"test-finalizer"},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Terminating,
		},
		{
			name: "HelmRelease with no UID (not yet created)",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
			},
			rl:          apiv1alpha1.PlatformCluster,
			expected:    apiv1alpha1.Pending,
			wantWorking: true,
		},
		{
			// helm-controller's end state after a prerequisite failure: it marks Reconciling at the start of
			// the reconcile and doesn't remove it when it fails.
			name: "helm-controller failure keeps reconciling but is not working",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:    meta.ReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  "ValuesError",
							Message: "could not resolve values",
						},
						{
							Type:    meta.ReconcilingCondition,
							Status:  metav1.ConditionTrue,
							Reason:  meta.ProgressingReason,
							Message: "Fulfilling prerequisites",
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Pending,
		},
		{
			// helm-controller after an install failure with retries left.
			name: "HelmRelease install failure keeps reconciling but is not working",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:    meta.ReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  "InstallFailed",
							Message: "boom",
						},
						{
							Type:   meta.ReconcilingCondition,
							Status: metav1.ConditionTrue,
							Reason: meta.ProgressingWithRetryReason,
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Pending,
		},
		{
			// source-controller's end state after a failed fetch: Reconciling stays, reason ProgressingWithRetry.
			name: "source-controller fetch failure keeps reconciling but is not working",
			obj: &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: sourcev1.OCIRepositoryStatus{
					Conditions: []metav1.Condition{
						{
							Type:    meta.ReadyCondition,
							Status:  metav1.ConditionFalse,
							Reason:  sourcev1.ReadOperationFailedReason,
							Message: "tag not found",
						},
						{
							Type:   sourcev1.FetchFailedCondition,
							Status: metav1.ConditionTrue,
							Reason: sourcev1.ReadOperationFailedReason,
						},
						{
							Type:   meta.ReconcilingCondition,
							Status: metav1.ConditionTrue,
							Reason: meta.ProgressingWithRetryReason,
						},
					},
				},
			},
			rl:       apiv1alpha1.PlatformCluster,
			expected: apiv1alpha1.Pending,
		},
		{
			name: "ready unknown while an action runs is working",
			obj: &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
				Status: helmv2.HelmReleaseStatus{
					Conditions: []metav1.Condition{
						{
							Type:    meta.ReadyCondition,
							Status:  metav1.ConditionUnknown,
							Reason:  meta.ProgressingReason,
							Message: "Running 'upgrade' action",
						},
						{
							Type:   meta.ReconcilingCondition,
							Status: metav1.ConditionTrue,
							Reason: meta.ProgressingReason,
						},
					},
				},
			},
			rl:          apiv1alpha1.PlatformCluster,
			expected:    apiv1alpha1.Pending,
			wantWorking: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := FluxStatus(tt.obj, tt.rl)
			assert.Equal(t, tt.expected, status.Phase)
			assert.Equal(t, tt.rl, status.Location)
			assert.Equal(t, tt.wantWorking, status.Working)
		})
	}
}

// TestHelmReleaseStatus tests the HelmReleaseStatus function
func TestHelmReleaseStatus(t *testing.T) {
	readyConditions := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	stalledConditions := []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse},
		{Type: "Stalled", Status: metav1.ConditionTrue},
	}
	stalledWithMessageConditions := []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse, Message: "boom"},
		{Type: "Stalled", Status: metav1.ConditionTrue},
	}
	tests := []struct {
		name            string
		hrConditions    []metav1.Condition
		hrDigest        string
		ociRevision     string
		expected        apiv1alpha1.InstancePhase
		expectedMessage string
		wantWorking     bool
	}{
		{
			name:         "ready for the current chart",
			hrConditions: readyConditions,
			hrDigest:     "sha256:current",
			ociRevision:  "2.16.0@sha256:current",
			expected:     apiv1alpha1.Ready,
		},
		{
			name:         "ready for the previous chart",
			hrConditions: readyConditions,
			hrDigest:     "sha256:previous",
			ociRevision:  "2.16.0@sha256:current",
			expected:     apiv1alpha1.Pending,
			wantWorking:  true,
		},
		{
			name:         "stalled on the current chart",
			hrConditions: stalledConditions,
			hrDigest:     "sha256:current",
			ociRevision:  "2.16.0@sha256:current",
			expected:     apiv1alpha1.Failed,
		},
		{
			name:         "stalled on the previous chart",
			hrConditions: stalledConditions,
			hrDigest:     "sha256:previous",
			ociRevision:  "2.16.0@sha256:current",
			expected:     apiv1alpha1.Pending,
			wantWorking:  true,
		},
		{
			name:         "stalled without an OCIRepository artifact",
			hrConditions: stalledConditions,
			hrDigest:     "sha256:previous",
			expected:     apiv1alpha1.Failed,
		},
		{
			name:         "ready for the current chart with a non-semver tag",
			hrConditions: readyConditions,
			hrDigest:     "latest@sha256:current",
			ociRevision:  "latest@sha256:current",
			expected:     apiv1alpha1.Ready,
		},
		{
			name:         "ready for the previous chart with a non-semver tag",
			hrConditions: readyConditions,
			hrDigest:     "latest@sha256:previous",
			ociRevision:  "latest@sha256:current",
			expected:     apiv1alpha1.Pending,
			wantWorking:  true,
		},
		{
			name:            "stalled on the previous chart keeps the Flux message",
			hrConditions:    stalledWithMessageConditions,
			hrDigest:        "sha256:previous",
			ociRevision:     "2.16.0@sha256:current",
			expected:        apiv1alpha1.Pending,
			expectedMessage: "boom",
			wantWorking:     true,
		},
		{
			name:         "stalled before any attempt",
			hrConditions: stalledWithMessageConditions,
			ociRevision:  "2.16.0@sha256:current",
			expected:     apiv1alpha1.Failed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ociRepo := &sourcev1.OCIRepository{}
			if tt.ociRevision != "" {
				ociRepo.Status.Artifact = &meta.Artifact{Revision: tt.ociRevision}
			}
			hr := &helmv2.HelmRelease{
				Status: helmv2.HelmReleaseStatus{Conditions: tt.hrConditions, LastAttemptedRevisionDigest: tt.hrDigest},
			}
			statusFunc := HelmReleaseStatus(NewManagedObject(ociRepo, ManagedObjectContext{}))
			status := statusFunc(hr, apiv1alpha1.PlatformCluster)
			assert.Equal(t, tt.expected, status.Phase)
			assert.Equal(t, apiv1alpha1.PlatformCluster, status.Location)
			assert.Contains(t, status.Message, tt.expectedMessage)
			assert.Equal(t, tt.wantWorking, status.Working)
		})
	}
}

func TestArtifactDigest(t *testing.T) {
	assert.Equal(t, "sha256:abc", artifactDigest("2.16.0@sha256:abc"))
	assert.Equal(t, "sha256:abc", artifactDigest("sha256:abc"))
}

func TestAttemptedArtifact(t *testing.T) {
	assert.True(t, attemptedArtifact("sha256:a", "3.0.0@sha256:a"))
	assert.True(t, attemptedArtifact("latest@sha256:a", "latest@sha256:a"))
	assert.True(t, attemptedArtifact("sha256:a", "sha256:a"))
	assert.False(t, attemptedArtifact("sha256:b", "latest@sha256:a"))
	assert.False(t, attemptedArtifact("sha256:b", "3.0.0@sha256:a"))
}

func TestSimpleStatus(t *testing.T) {
	tests := []struct {
		name     string
		obj      client.Object
		rl       apiv1alpha1.ResourceLocation
		expected apiv1alpha1.InstancePhase
	}{
		{
			name: "object with UID - ready",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
					UID:       "test-uid",
				},
			},
			rl:       apiv1alpha1.ManagedControlPlane,
			expected: apiv1alpha1.Ready,
		},
		{
			name: "object without UID - pending",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
			},
			rl:       apiv1alpha1.ManagedControlPlane,
			expected: apiv1alpha1.Pending,
		},
		{
			name: "object being deleted - terminating",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test",
					Namespace:         "test-ns",
					UID:               "test-uid",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
					Finalizers:        []string{"test-finalizer"},
				},
			},
			rl:       apiv1alpha1.ManagedControlPlane,
			expected: apiv1alpha1.Terminating,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := SimpleStatus(tt.obj, tt.rl)
			assert.Equal(t, tt.expected, status.Phase)
			assert.Equal(t, tt.rl, status.Location)
		})
	}
}

// TestSetManagedBy tests the SetManagedBy function
func TestSetManagedBy(t *testing.T) {
	tests := []struct {
		name           string
		obj            client.Object
		existingLabels map[string]string
	}{
		{
			name: "object with no labels",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
				},
			},
			existingLabels: nil,
		},
		{
			name: "object with existing labels",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test-ns",
					Labels: map[string]string{
						"existing": "label",
					},
				},
			},
			existingLabels: map[string]string{"existing": "label"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			SetManagedBy(tt.obj)
			labels := tt.obj.GetLabels()
			assert.NotNil(t, labels)
			assert.Equal(t, "service-provider-flux", labels[LabelManagedBy])
			// Verify existing labels are preserved
			for k, v := range tt.existingLabels {
				assert.Equal(t, v, labels[k])
			}
		})
	}
}

// TestObjectID tests the ObjectID function
func TestObjectID(t *testing.T) {
	tests := []struct {
		name     string
		obj      client.Object
		expected string
	}{
		{
			name: "namespaced object",
			obj: &corev1.Secret{
				TypeMeta: metav1.TypeMeta{
					Kind: "Secret",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-secret",
					Namespace: "my-ns",
				},
			},
			expected: "Secret/my-ns/my-secret",
		},
		{
			name: "cluster-scoped object",
			obj: &corev1.Namespace{
				TypeMeta: metav1.TypeMeta{
					Kind: "Namespace",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: "my-namespace",
				},
			},
			expected: "Namespace//my-namespace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ObjectID(tt.obj)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestManagedObject tests the ManagedObject interface implementation
func TestManagedObject(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test-ns",
		},
	}

	t.Run("with all options", func(t *testing.T) {
		reconcileCalled := false
		mo := NewManagedObject(secret, ManagedObjectContext{
			ReconcileFunc: func(ctx context.Context, o client.Object) error {
				reconcileCalled = true
				return nil
			},
			DependsOn:      []ManagedObject{},
			DeletionPolicy: Orphan,
			StatusFunc:     SimpleStatus,
		})

		assert.Equal(t, secret, mo.GetObject())
		assert.Equal(t, Orphan, mo.GetDeletionPolicy())
		assert.Empty(t, mo.GetDependencies())

		err := mo.Reconcile(context.Background())
		assert.NoError(t, err)
		assert.True(t, reconcileCalled)
	})

	t.Run("with default deletion policy", func(t *testing.T) {
		mo := NewManagedObject(secret, ManagedObjectContext{})
		assert.Equal(t, Delete, mo.GetDeletionPolicy())
	})

	t.Run("with nil reconcile func", func(t *testing.T) {
		mo := NewManagedObject(secret, ManagedObjectContext{})
		err := mo.Reconcile(context.Background())
		assert.NoError(t, err)
	})

	t.Run("with nil status func", func(t *testing.T) {
		mo := NewManagedObject(secret, ManagedObjectContext{})
		status := mo.GetStatus(apiv1alpha1.PlatformCluster)
		assert.Equal(t, apiv1alpha1.Unknown, status.Phase)
	})

	t.Run("reconcile returns error", func(t *testing.T) {
		expectedErr := errors.New("reconcile failed")
		mo := NewManagedObject(secret, ManagedObjectContext{
			ReconcileFunc: func(ctx context.Context, o client.Object) error {
				return expectedErr
			},
		})
		err := mo.Reconcile(context.Background())
		assert.Equal(t, expectedErr, err)
	})
}

// TestNoOp tests the NoOp function
func TestNoOp(t *testing.T) {
	secret := &corev1.Secret{}
	err := NoOp(context.Background(), secret)
	assert.NoError(t, err)
}

// TestAllDeleted tests the AllDeleted function
func TestAllDeleted(t *testing.T) {
	tests := []struct {
		name     string
		results  []Result
		expected bool
	}{
		{
			name:     "empty results",
			results:  []Result{},
			expected: true,
		},
		{
			name: "all deleted",
			results: []Result{
				{OperationResult: OperationResultDeleted},
				{OperationResult: OperationResultDeleted},
			},
			expected: true,
		},
		{
			name: "some not deleted",
			results: []Result{
				{OperationResult: OperationResultDeleted},
				{OperationResult: OperationResultDeletionRequested},
			},
			expected: false,
		},
		{
			name: "none deleted",
			results: []Result{
				{OperationResult: OperationResultDeletionRequested},
				{OperationResult: OperationResultDeletionRequested},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := AllDeleted(tt.results)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestManager tests the Manager interface implementation
func TestManager(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = helmv2.AddToScheme(scheme)
	_ = sourcev1.AddToScheme(scheme)

	t.Run("Apply creates objects", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		cluster := &testManagedCluster{
			client:      fakeClient,
			clusterType: PlatformCluster,
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test-ns",
			},
		}
		mo := NewManagedObject(secret, ManagedObjectContext{
			ReconcileFunc: func(ctx context.Context, o client.Object) error {
				s := o.(*corev1.Secret)
				s.Data = map[string][]byte{"key": []byte("value")}
				return nil
			},
			StatusFunc: SimpleStatus,
		})
		cluster.objects = []ManagedObject{mo}

		mgr := NewManager()
		mgr.AddCluster(cluster)

		results, gotErr := mgr.Apply(context.Background())
		assert.NoError(t, gotErr)
		assert.Len(t, results, 1)
		assert.NoError(t, results[0].Error)

		// Verify object was created
		var created corev1.Secret
		err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-secret", Namespace: "test-ns"}, &created)
		assert.NoError(t, err)
		assert.Equal(t, []byte("value"), created.Data["key"])
	})

	t.Run("Delete removes objects", func(t *testing.T) {
		existingSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test-ns",
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()
		cluster := &testManagedCluster{
			client:      fakeClient,
			clusterType: PlatformCluster,
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test-ns",
			},
		}
		mo := NewManagedObject(secret, ManagedObjectContext{
			DeletionPolicy: Delete,
		})
		cluster.objects = []ManagedObject{mo}

		mgr := NewManager()
		mgr.AddCluster(cluster)

		results, err := mgr.Delete(context.Background())
		assert.NoError(t, err)
		assert.Len(t, results, 1)
		assert.NoError(t, results[0].Error)
		// First delete call returns deletionRequested since object exists
		assert.Equal(t, OperationResultDeletionRequested, results[0].OperationResult)
	})

	t.Run("Delete orphans objects with Orphan policy", func(t *testing.T) {
		existingSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test-ns",
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()
		cluster := &testManagedCluster{
			client:      fakeClient,
			clusterType: PlatformCluster,
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test-ns",
			},
		}
		mo := NewManagedObject(secret, ManagedObjectContext{
			DeletionPolicy: Orphan,
		})
		cluster.objects = []ManagedObject{mo}

		mgr := NewManager()
		mgr.AddCluster(cluster)

		results, gotErr := mgr.Delete(context.Background())
		assert.NoError(t, gotErr)
		assert.Len(t, results, 1)
		assert.NoError(t, results[0].Error)
		assert.Equal(t, OperationResultOrphaned, results[0].OperationResult)

		// Verify object still exists
		var existing corev1.Secret
		err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-secret", Namespace: "test-ns"}, &existing)
		assert.NoError(t, err)
	})
}

// Helper types and functions

type testManagedCluster struct {
	client      client.Client
	objects     []ManagedObject
	clusterType ClusterType
}

func (t *testManagedCluster) AddObject(o ManagedObject) {
	t.objects = append(t.objects, o)
}

func (t *testManagedCluster) GetObjects() []ManagedObject {
	return t.objects
}

func (t *testManagedCluster) GetDefaultNamespace() string {
	return "default"
}

func (t *testManagedCluster) GetHostAndPort() (string, string) {
	return "localhost", "6443"
}

func (t *testManagedCluster) GetConfig() *rest.Config {
	return nil
}

func (t *testManagedCluster) GetClient() client.Client {
	return t.client
}

func (t *testManagedCluster) GetCluster() *clusters.Cluster {
	return nil
}

func (t *testManagedCluster) GetClusterType() ClusterType {
	return t.clusterType
}
