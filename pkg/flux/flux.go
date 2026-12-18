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
	"fmt"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/runtime/conditions"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"

	apiv1alpha1 "github.com/openmcp-project/service-provider-flux/api/v1alpha1"
)

const (
	// DefaultFluxNamespace is the default namespace where Flux components are deployed on the ManagedControlPlane
	DefaultFluxNamespace = "flux-system"
	// OCIRepositoryName is the name of the Flux OCIRepository resource
	OCIRepositoryName = "flux"
	// HelmReleaseName is the name of the Flux HelmRelease resource
	HelmReleaseName = "flux"
)

// ManageFluxResourcesParams groups all parameters to create the required manage flux resources
type ManageFluxResourcesParams struct {
	// Cluster defines where the resources will be created
	Cluster ManagedCluster
	// MCPNamespace defines the namespace name that deploy ESO
	MCPNamespace string
	// ChartPullSecretName defines the name of the secret copy that will be placed in the Cluster namespace
	ChartPullSecretName string
	// Obj is the tenant API object that is being reconciled
	Obj *apiv1alpha1.Flux
	// ProviderConfig of the current reconciliation context
	ProviderConfig *apiv1alpha1.ProviderConfig
	// ClusterContext of the current reconciliation context
	ClusterContext clusteraccess.ClusterContext
	// RequestedVersion is the version of flux that a user requested through the onboarding API
	RequestedVersion apiv1alpha1.FluxVersion
}

// ManageFluxResources configures OCIRepository and HelmRelease on the platform cluster.
func ManageFluxResources(p ManageFluxResourcesParams) {
	ociRepo := NewManagedObject(&sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OCIRepositoryName,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			ociRepo, ok := o.(*sourcev1.OCIRepository)
			if !ok {
				return fmt.Errorf("expected *sourcev1.OCIRepository, got %T", o)
			}
			if p.RequestedVersion.ChartURL == nil {
				// this should never happen as long as defaulting works properly
				return fmt.Errorf("missing ChartURL definition for Flux version %s", p.RequestedVersion.Version)
			}
			ociRepo.Spec = sourcev1.OCIRepositorySpec{
				Interval: &metav1.Duration{Duration: p.ProviderConfig.PollInterval()},
				URL:      *p.RequestedVersion.ChartURL,
				Reference: &sourcev1.OCIRepositoryRef{
					Tag: p.RequestedVersion.ChartVersion,
				},
			}
			if p.ChartPullSecretName != "" {
				ociRepo.Spec.SecretRef = &meta.LocalObjectReference{
					Name: p.ChartPullSecretName,
				}
			}
			return nil
		},
		DependsOn:      []ManagedObject{},
		DeletionPolicy: Delete,
		StatusFunc:     FluxStatus,
	})
	p.Cluster.AddObject(ociRepo)

	helmRelease := NewManagedObject(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HelmReleaseName,
			Namespace: p.Cluster.GetDefaultNamespace(),
		},
	}, ManagedObjectContext{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			helmRelease, ok := o.(*helmv2.HelmRelease)
			if !ok {
				return fmt.Errorf("expected *helmv2.HelmRelease, got %T", o)
			}
			helmRelease.Spec = helmv2.HelmReleaseSpec{
				Interval: metav1.Duration{Duration: p.ProviderConfig.PollInterval()},
				ChartRef: &helmv2.CrossNamespaceSourceReference{
					Kind:      "OCIRepository",
					Name:      OCIRepositoryName,
					Namespace: p.Cluster.GetDefaultNamespace(),
				},
				KubeConfig: &meta.KubeConfigReference{
					SecretRef: &meta.SecretKeyReference{
						Name: p.ClusterContext.MCPAccessSecretKey.Name,
						Key:  "kubeconfig",
					},
				},
				Install: &helmv2.Install{
					CRDs:            helmv2.Create,
					CreateNamespace: true,
					Remediation: &helmv2.InstallRemediation{
						Retries: 3,
					},
				},
				Upgrade: &helmv2.Upgrade{
					CRDs: helmv2.CreateReplace,
					Remediation: &helmv2.UpgradeRemediation{
						Retries:  3,
						Strategy: ptr.To(helmv2.RollbackRemediationStrategy),
					},
				},
				Uninstall: &helmv2.Uninstall{
					KeepHistory: false,
					Timeout:     &metav1.Duration{Duration: 5 * time.Minute},
				},
				DriftDetection: &helmv2.DriftDetection{
					Mode: helmv2.DriftDetectionEnabled,
				},
				Values:           p.RequestedVersion.Values,
				TargetNamespace:  p.MCPNamespace,
				StorageNamespace: p.MCPNamespace,
			}
			return nil
		},
		DependsOn:      []ManagedObject{ociRepo},
		DeletionPolicy: Delete,
		StatusFunc:     HelmReleaseStatus(ociRepo),
	})
	p.Cluster.AddObject(helmRelease)
}

// FluxStatus indicates whether the given Flux object is in phase terminating, pending, failed or ready.
// Flux stamps the generation it reconciled on each condition. Until the Ready condition carries the
// current generation, it belongs to an older spec, so the object is pending. An object that Flux has
// stopped retrying (Stalled=True) is failed. For a pending object, Status.Working reports whether Flux is
// still busy with the current generation, as opposed to having failed on it without stalling.
func FluxStatus(o client.Object, rl apiv1alpha1.ResourceLocation) Status { //nolint:revive // name matches ESO pattern
	fluxObject, ok := o.(conditions.Getter)
	if !ok {
		return Status{
			Phase:    apiv1alpha1.Unknown,
			Message:  fmt.Sprintf("Object %T does not implement conditions.Getter", o),
			Location: rl,
		}
	}
	if !o.GetDeletionTimestamp().IsZero() {
		return Status{
			Phase:    apiv1alpha1.Terminating,
			Message:  "Resource is terminating.",
			Location: rl,
		}
	}
	ready := conditions.Get(fluxObject, meta.ReadyCondition)
	if ready != nil && ready.ObservedGeneration != o.GetGeneration() {
		// The Ready condition belongs to an older spec, so Flux still has to reconcile the current one.
		return Status{
			Phase:    apiv1alpha1.Pending,
			Message:  "Waiting for Flux to reconcile the latest changes",
			Location: rl,
			Working:  true,
		}
	}
	if conditions.IsTrue(fluxObject, meta.ReadyCondition) {
		return Status{
			Phase:    apiv1alpha1.Ready,
			Message:  "Resource is ready",
			Location: rl,
		}
	}
	if conditions.IsTrue(fluxObject, meta.StalledCondition) {
		return Status{
			Phase:    apiv1alpha1.Failed,
			Message:  conditions.GetMessage(fluxObject, meta.StalledCondition),
			Location: rl,
		}
	}
	// Ready is False, Unknown, or absent for the current generation, and the object is not stalled. Flux is
	// working while it hasn't reached a verdict: no Ready condition yet, or Ready=Unknown (helm-controller and
	// source-controller set Unknown while they run an action). Ready=False is a failure on the current
	// generation. Reconciling=True can't tell busy from failed: Flux keeps it after a failed reconcile until
	// one succeeds.
	working := ready == nil || ready.Status == metav1.ConditionUnknown
	return Status{
		Phase:    apiv1alpha1.Pending,
		Message:  "Resource is not ready",
		Location: rl,
		Working:  working,
	}
}

// HelmReleaseStatus returns a StatusFunc for a HelmRelease that installs the chart of the given OCIRepository.
// The chart version is set on the OCIRepository, so a version change doesn't change the HelmRelease's
// generation, and its Ready or Stalled condition can still belong to the previous chart. helm-controller
// records which artifact it last attempted; until that refers to the OCIRepository's current artifact, the
// HelmRelease is pending, and Flux's own failure message is kept in the status message. With no current
// artifact there is nothing to catch up to, so the HelmRelease keeps its own status.
func HelmReleaseStatus(source ManagedObject) StatusFunc {
	return func(o client.Object, rl apiv1alpha1.ResourceLocation) Status {
		status := FluxStatus(o, rl)
		if status.Phase != apiv1alpha1.Ready && status.Phase != apiv1alpha1.Failed {
			return status
		}
		hr, ok := o.(*helmv2.HelmRelease)
		if !ok {
			return status
		}
		ociRepo, ok := source.GetObject().(*sourcev1.OCIRepository)
		if !ok || ociRepo.Status.Artifact == nil {
			return status
		}
		// An empty digest with Stalled=True is a stall before any attempt (e.g. an invalid CEL expression), which belongs to the current spec.
		if hr.Status.LastAttemptedRevisionDigest == "" && conditions.IsStalled(hr) {
			return status
		}
		if !attemptedArtifact(hr.Status.LastAttemptedRevisionDigest, ociRepo.Status.Artifact.Revision) {
			// The verdict belongs to an older chart; Flux still has to apply the current one, so it is working.
			return Status{
				Phase:    apiv1alpha1.Pending,
				Message:  waitingForChartMessage(hr),
				Location: rl,
				Working:  true,
			}
		}
		return status
	}
}

// waitingForChartMessage returns the pending message for a HelmRelease that hasn't attempted the current chart
// yet, with Flux's own failure message appended if its Ready condition is false.
func waitingForChartMessage(hr *helmv2.HelmRelease) string {
	message := "Waiting for Flux to apply the current chart"
	if ready := conditions.Get(hr, meta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse && ready.Message != "" {
		message += ": " + ready.Message
	}
	return message
}

// attemptedArtifact reports whether a HelmRelease's lastAttemptedRevisionDigest refers to the OCIRepository
// artifact revision. helm-controller records only the digest part of "<tag>@<digest>" for a semver tag and the
// whole revision for any other tag (mutateChartWithSourceRevision).
func attemptedArtifact(lastAttemptedRevisionDigest, revision string) bool {
	return lastAttemptedRevisionDigest == revision || lastAttemptedRevisionDigest == artifactDigest(revision)
}

// artifactDigest returns the digest part of an OCIRepository artifact revision, which is either
// "<tag>@<digest>" or "<digest>".
func artifactDigest(revision string) string {
	if _, digest, found := strings.Cut(revision, "@"); found {
		return digest
	}
	return revision
}
