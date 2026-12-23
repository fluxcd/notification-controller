/*
Copyright 2025 The Flux authors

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

package server

import (
	"context"
	"testing"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
	"github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	apiv1 "github.com/fluxcd/notification-controller/api/v1"
)

func Test_newCommitStatus(t *testing.T) {
	tests := []struct {
		expression   string
		notification *eventv1.Event
		alert        *apiv1.Alert
		provider     *apiv1.Provider
		wantResult   string
		wantErr      bool
	}{
		{
			expression: "event.involvedObject.kind + '/' + event.involvedObject.name + '/' + event.metadata.environment + '/' + provider.metadata.uid + '/' + alert.metadata.name",
			notification: &eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind: "Kustomization",
					Name: "gitops-system",
				},
				Metadata: map[string]string{
					"environment": "production",
				},
			},
			alert: &apiv1.Alert{
				Name: "test-alert",
			},
			provider: &apiv1.Provider{
				UID: "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
			},
			wantResult: "Kustomization/gitops-system/production/0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a/test-alert",
		},
		{
			expression: "(event.involvedObject.kind + '/' + event.involvedObject.name + '/' + event.metadata.environment + '/' + provider.metadata.uid + '/' + alert.metadata.name).lowerAscii()",
			notification: &eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind: "Kustomization",
					Name: "gitops-system",
				},
				Metadata: map[string]string{
					"environment": "production",
				},
			},
			alert: &apiv1.Alert{
				Name: "test-alert",
			},
			provider: &apiv1.Provider{
				UID: "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
			},
			wantResult: "kustomization/gitops-system/production/0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a/test-alert",
		},
		{
			expression: "event.involvedObject.kind + '/' + event.involvedObject.name + '/' + notification.metadata.name",
			notification: &eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind: "Kustomization",
					Name: "gitops-system",
				},
				Metadata: map[string]string{
					"environment": "production",
				},
			},
			alert: &apiv1.Alert{
				Name: "test-alert",
			},
			provider: &apiv1.Provider{
				UID: "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
			},
			wantErr: true,
		},
		{
			expression: "kustomization.metadata.name + '/' + provider.metadata.uid",
			notification: &eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind: "Kustomization",
					Name: "gitops-system",
				},
			},
			provider: &apiv1.Provider{
				UID: "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
			},
			alert: &apiv1.Alert{
				Name: "test-alert",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.expression, func(t *testing.T) {
			g := NewWithT(t)

			scheme := runtime.NewScheme()
			g.Expect(apiv1.AddToScheme(scheme)).ToNot(HaveOccurred())
			g.Expect(corev1.AddToScheme(scheme)).ToNot(HaveOccurred())

			result, err := newCommitStatus(context.Background(), tt.expression, tt.notification, tt.alert, tt.provider)
			g.Expect(err != nil).To(Equal(tt.wantErr))
			g.Expect(result).To(Equal(tt.wantResult))
		})
	}
}

func TestCommitStatusTargetURL(t *testing.T) {
	event := &eventv1.Event{InvolvedObject: corev1.ObjectReference{Kind: "Kustomization", Name: "app"}}
	alert := &apiv1.Alert{Name: "deploy"}
	for _, tt := range []struct {
		name, expr, wantURL string
		wantErr             bool
	}{
		{name: "not configured"},
		{name: "empty result", expr: "''"},
		{name: "all variables", expr: "'https://example.com/' + provider.metadata.name + '/' + alert.metadata.name + '/' + event.involvedObject.name", wantURL: "https://example.com/github/deploy/app"},
		{name: "non-string result", expr: "true", wantErr: true},
		{name: "missing field", expr: "event.missing", wantErr: true},
		{name: "relative URL", expr: "'/app'", wantErr: true},
		{name: "unsupported scheme", expr: "'file:///tmp/app'", wantErr: true},
		{name: "missing host", expr: "'https://'", wantErr: true},
		{name: "credentials", expr: "'https://user:password@example.com'", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			provider := &apiv1.Provider{Name: "github", UID: "1234-5678",
				Spec: apiv1.ProviderSpec{Type: apiv1.GitHubProvider, CommitStatusTargetURLExpr: tt.expr}}
			status, err := createCommitStatus(t.Context(), provider, event, alert)
			if tt.wantErr {
				g.Expect(err).To(MatchError(ContainSubstring("spec.commitStatusTargetURLExpr")))
				g.Expect(err.Error()).NotTo(ContainSubstring("password"))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(status.name).To(Equal("kustomization/app/1234"))
			g.Expect(status.targetURL).To(Equal(tt.wantURL))
		})
	}
}

func Test_generateDefaultCommitStatus(t *testing.T) {
	statusIDTests := []struct {
		name        string
		providerUID string
		event       eventv1.Event
		want        string
	}{
		{
			name:        "simple event case",
			providerUID: "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
			event: eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind: "Kustomization",
					Name: "gitops-system",
				},
				Reason: meta.ReconciliationSucceededReason,
			},
			want: "kustomization/gitops-system/0c9c2e41",
		},
	}

	for _, tt := range statusIDTests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			id := generateDefaultCommitStatus(tt.providerUID, tt.event)

			g.Expect(id).To(Equal(tt.want))
		})
	}
}
