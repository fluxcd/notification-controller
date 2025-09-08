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

package notifier

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elazarl/goproxy"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
)

func TestOTEL_Post(t *testing.T) {
	// Queue, batch size and delay environment settings must not drop the
	// single span or export it before ForceFlush reports the export result.
	t.Setenv("OTEL_BSP_MAX_QUEUE_SIZE", "0")
	t.Setenv("OTEL_BSP_MAX_EXPORT_BATCH_SIZE", "1")
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "1")

	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			g := NewWithT(t)
			bodies := make(chan []byte, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				g.Expect(r.Method).To(Equal(http.MethodPost))
				g.Expect(r.Header.Get("Content-Type")).To(ContainSubstring("application/x-protobuf"))
				body, err := io.ReadAll(io.LimitReader(r.Body, maxResponseBodyBytes))
				g.Expect(err).ToNot(HaveOccurred())
				bodies <- body
				w.WriteHeader(status)
			}))
			defer ts.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			n, err := NewOTEL(ctx, &notifierOptions{
				URL: ts.URL,
				AlertMetadata: metav1.ObjectMeta{
					Name:      "test-alert",
					Namespace: "test-namespace",
					UID:       "test-alert-uid",
				},
			})
			g.Expect(err).ToNot(HaveOccurred())
			tracer := n.(*OTLPTracer)
			g.Expect(err).ToNot(HaveOccurred())
			defer tracer.tracerExporter.Shutdown(context.Background())

			event := testEvent()
			event.Metadata["cluster"] = "my-cluster"
			event.Metadata["region"] = "us-east-2"
			event.Metadata["env"] = "prod"
			err = tracer.Post(ctx, event)
			if status == http.StatusOK {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring("500 Internal Server Error")))
				g.Expect(errors.Unwrap(err)).ToNot(BeNil())
			}

			var body []byte
			g.Expect(bodies).To(Receive(&body))
			g.Expect(string(body)).To(ContainSubstring(event.InvolvedObject.Name))
			g.Expect(string(body)).To(ContainSubstring(event.InvolvedObject.Kind))
			g.Expect(string(body)).To(ContainSubstring(event.InvolvedObject.Namespace))
			g.Expect(string(body)).To(ContainSubstring("my-cluster"))
			g.Expect(string(body)).To(ContainSubstring("us-east-2"))
			g.Expect(string(body)).To(ContainSubstring("prod"))
		})
	}
}

func TestOTEL_PostShutdown(t *testing.T) {
	shutdownErr := errors.New("shutdown failed")
	for _, tt := range []struct {
		name           string
		status         int
		skip           bool
		cancelOnExport bool
		shutdownErr    error
		wantErr        string
	}{
		{name: "success", status: http.StatusOK},
		{name: "export failure", status: http.StatusInternalServerError, wantErr: "failed to flush OTEL trace:"},
		{name: "HelmRepository skipped", skip: true},
		{name: "canceled export", status: http.StatusOK, cancelOnExport: true, wantErr: "context canceled"},
		{name: "shutdown failure", status: http.StatusOK, shutdownErr: shutdownErr},
		{name: "export failure takes precedence", status: http.StatusInternalServerError, shutdownErr: shutdownErr, wantErr: "failed to flush OTEL trace:"},
		{name: "skipped shutdown failure", skip: true, shutdownErr: shutdownErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var logs []string
			ctx = log.IntoContext(ctx, funcr.New(func(prefix, args string) {
				logs = append(logs, args)
			}, funcr.Options{Verbosity: 1}))
			var requests atomic.Int32
			var closed atomic.Int32
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, err := io.Copy(io.Discard, r.Body)
				g.Expect(err).ToNot(HaveOccurred())
				if tt.cancelOnExport {
					cancel()
					<-r.Context().Done()
					return
				}
				w.WriteHeader(tt.status)
			}))
			ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					closed.Add(1)
				}
			}
			ts.Start()
			defer ts.Close()

			transport := newTransport(nil, nil)
			client := &otelShutdownClient{
				Client: otlptracehttp.NewClient(
					otlptracehttp.WithEndpointURL(ts.URL),
					otlptracehttp.WithHTTPClient(&http.Client{Transport: transport, Timeout: 10 * time.Second}),
				),
				shutdownErr: tt.shutdownErr,
			}
			exporter, err := otlptrace.New(ctx, client)
			g.Expect(err).ToNot(HaveOccurred())
			defer exporter.Shutdown(context.Background())
			tracer := &OTLPTracer{
				tracerExporter: exporter,
				transport:      transport,
				AlertMetadata:  metav1.ObjectMeta{Name: "alert", Namespace: "default"},
			}
			event := testEvent()
			if tt.skip {
				event.InvolvedObject.Kind = "HelmRepository"
			}
			err = tracer.Post(ctx, event)
			if tt.wantErr == "" {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			}
			if tt.shutdownErr != nil {
				g.Expect(errors.Is(err, shutdownErr)).To(BeFalse())
				g.Expect(logs).To(ContainElement(ContainSubstring("Failed to shut down OTEL tracer")))
				g.Expect(logs).To(ContainElement(ContainSubstring(shutdownErr.Error())))
			}
			if tt.cancelOnExport {
				g.Expect(errors.Is(err, context.Canceled)).To(BeTrue())
			}
			g.Expect(client.stops.Load()).To(Equal(int32(1)))
			if tt.skip {
				g.Expect(requests.Load()).To(BeZero())
			} else {
				g.Expect(requests.Load()).To(Equal(int32(1)))
				g.Eventually(closed.Load, 5*time.Second).Should(Equal(int32(1)))
			}
		})
	}
}

func TestOTEL_HTTPTransport(t *testing.T) {
	for _, mode := range []string{"proxy", "TLS", "proxy and TLS"} {
		for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
			t.Run(mode+"/"+http.StatusText(status), func(t *testing.T) {
				g := NewWithT(t)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				var requests, proxyRequests, closed atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					g.Expect(r.Method).To(Equal(http.MethodPost))
					g.Expect(r.URL.Path).To(Equal("/v1/traces"))
					if mode == "proxy" {
						g.Expect(r.URL.IsAbs()).To(BeTrue())
						g.Expect(r.URL.Host).To(Equal("collector.invalid"))
						g.Expect(r.Header.Get("Proxy-Authorization")).To(Equal("Basic dXNlcjpwYXNz"))
						proxyRequests.Add(1)
					} else {
						g.Expect(r.TLS).ToNot(BeNil())
					}
					_, err := io.Copy(io.Discard, r.Body)
					g.Expect(err).ToNot(HaveOccurred())
					w.WriteHeader(status)
				}))
				server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateClosed {
						closed.Add(1)
					}
				}
				var proxyURL *url.URL
				var tlsConfig *tls.Config
				address := "http://collector.invalid"
				if mode == "proxy" {
					server.Start()
					proxyURL = parseProxyURL(t, server.URL)
				} else {
					server.StartTLS()
					address = server.URL
					pool := x509.NewCertPool()
					pool.AddCert(server.Certificate())
					tlsConfig = &tls.Config{RootCAs: pool}
					if mode == "proxy and TLS" {
						proxyHandler := goproxy.NewProxyHttpServer()
						proxyHandler.ConnectDial = func(network, addr string) (net.Conn, error) {
							g.Expect(addr).To(Equal(server.Listener.Addr().String()))
							return net.DialTimeout(network, server.Listener.Addr().String(), time.Second)
						}
						proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							g.Expect(r.Method).To(Equal(http.MethodConnect))
							g.Expect(r.Header.Get("Proxy-Authorization")).To(Equal("Basic dXNlcjpwYXNz"))
							proxyRequests.Add(1)
							proxyHandler.ServeHTTP(w, r)
						}))
						defer proxy.Close()
						proxyURL = parseProxyURL(t, proxy.URL)
					}
				}
				defer server.Close()
				if proxyURL != nil {
					proxyURL.User = url.UserPassword("user", "pass")
				}
				n, err := NewOTEL(ctx, &notifierOptions{
					URL:           address + "/v1/traces",
					ProxyURL:      proxyURL,
					TLSConfig:     tlsConfig,
					AlertMetadata: metav1.ObjectMeta{Name: "alert", Namespace: "default"},
				})
				g.Expect(err).ToNot(HaveOccurred())
				tracer := n.(*OTLPTracer)
				defer tracer.tracerExporter.Shutdown(context.Background())

				err = tracer.Post(ctx, testEvent())
				if status == http.StatusOK {
					g.Expect(err).ToNot(HaveOccurred())
				} else {
					g.Expect(err).To(MatchError(ContainSubstring("500 Internal Server Error")))
				}
				g.Expect(requests.Load()).To(Equal(int32(1)))
				if proxyURL != nil {
					g.Expect(proxyRequests.Load()).To(Equal(int32(1)))
				}
				g.Eventually(closed.Load, 5*time.Second).Should(Equal(int32(1)))
			})
		}
	}
}

type otelShutdownClient struct {
	otlptrace.Client
	shutdownErr error
	stops       atomic.Int32
}

func (c *otelShutdownClient) Stop(ctx context.Context) error {
	c.stops.Add(1)
	return errors.Join(c.Client.Stop(ctx), c.shutdownErr)
}

// otlpCollector is a fake OTLP/HTTP collector recording the received spans.
type otlpCollector struct {
	mu       sync.Mutex
	spans    []*tracepb.Span
	requests []*http.Request
}

func newOTLPCollector(t *testing.T) (*httptest.Server, *otlpCollector) {
	t.Helper()
	c := &otlpCollector{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxResponseBodyBytes))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.requests = append(c.requests, r)
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				c.spans = append(c.spans, ss.Spans...)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)
	return ts, c
}

// last returns the most recently received span. The provider uses a
// SimpleSpanProcessor, so the span is exported before Post returns.
func (c *otlpCollector) last(g *WithT) *tracepb.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	g.Expect(c.spans).ToNot(BeEmpty())
	return c.spans[len(c.spans)-1]
}

func fluxObject(apiVersion, kind, namespace, name, uid string, labels map[string]string,
	spec, status map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.SetUID(types.UID(uid))
	obj.SetLabels(labels)
	if spec != nil {
		obj.Object["spec"] = spec
	}
	if status != nil {
		obj.Object["status"] = status
	}
	return obj
}

func apiVersionFor(kind string) string {
	switch kind {
	case "Kustomization":
		return kustomizeAPIVersion
	case "HelmRelease":
		return "helm.toolkit.fluxcd.io/v2"
	default:
		return sourceAPIVersion
	}
}

func managedBy(namespace, name string) map[string]string {
	return map[string]string{
		kustomizeNameLabel:      name,
		kustomizeNamespaceLabel: namespace,
	}
}

func kustomizationObject(namespace, name, uid, revision string, labels map[string]string) *unstructured.Unstructured {
	return fluxObject(kustomizeAPIVersion, "Kustomization", namespace, name, uid, labels,
		nil, map[string]any{"lastAppliedRevision": revision})
}

func TestOTEL_PostHierarchy(t *testing.T) {
	const alertUID = "test-alert-uid"

	spanKey := func(uid, revision string) []byte {
		id := newSpanID(uid, revision)
		return id[:]
	}
	traceKey := func(revision string) []byte {
		id := newTraceID(alertUID, revision)
		return id[:]
	}

	event := func(kind, namespace, name, uid, revision string) eventv1.Event {
		e := testEvent()
		e.InvolvedObject = corev1.ObjectReference{
			APIVersion: apiVersionFor(kind),
			Kind:       kind,
			Namespace:  namespace,
			Name:       name,
			UID:        types.UID(uid),
		}
		if revision != "" {
			e.Metadata["revision"] = revision
		}
		return e
	}

	tests := []struct {
		name                 string
		alertNamespace       string
		noCrossNamespaceRefs bool
		objects              []client.Object
		event                eventv1.Event
		// wantTrace is the revision the trace ID is derived from, empty
		// when the trace ID is expected to be random.
		wantTrace string
		// wantSpan is the expected span ID, nil when it is expected to be random.
		wantSpan []byte
		// wantParent is the expected parent span ID, nil for none.
		wantParent []byte
	}{
		{
			name:      "source without parents is the root of its revision trace",
			event:     event("GitRepository", "flux-system", "app", "git-uid", "main@sha1:c"),
			wantTrace: "main@sha1:c",
			wantSpan:  spanKey("git-uid", "main@sha1:c"),
		},
		{
			name: "source under a chain of Kustomizations links to the closest one",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "app", "git-uid", managedBy("flux-system", "apps"), nil, nil),
				kustomizationObject("flux-system", "apps", "apps-uid", "main@sha1:a", managedBy("flux-system", "root")),
				// The root Kustomization applies its own manifest.
				kustomizationObject("flux-system", "root", "root-uid", "main@sha1:b", managedBy("flux-system", "root")),
			},
			event:      event("GitRepository", "flux-system", "app", "git-uid", "main@sha1:c"),
			wantTrace:  "main@sha1:b",
			wantSpan:   spanKey("git-uid", "main@sha1:c"),
			wantParent: spanKey("apps-uid", "main@sha1:a"),
		},
		{
			name: "source managed by a self-managed Kustomization terminates",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "flux-system", "git-uid", managedBy("flux-system", "flux-system"), nil, nil),
				kustomizationObject("flux-system", "flux-system", "ks-uid", "main@sha1:a", managedBy("flux-system", "flux-system")),
			},
			event:      event("GitRepository", "flux-system", "flux-system", "git-uid", "main@sha1:a"),
			wantTrace:  "main@sha1:a",
			wantSpan:   spanKey("git-uid", "main@sha1:a"),
			wantParent: spanKey("ks-uid", "main@sha1:a"),
		},
		{
			name: "source reconciled by the Kustomization managing it is the root of its revision",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "flux-system", "git-uid", managedBy("flux-system", "flux-system"), nil, nil),
				fluxObject(kustomizeAPIVersion, "Kustomization", "flux-system", "flux-system", "ks-uid", managedBy("flux-system", "flux-system"),
					map[string]any{"sourceRef": map[string]any{"kind": "GitRepository", "name": "flux-system"}},
					map[string]any{"lastAppliedRevision": "main@sha1:a"}),
			},
			event:     event("GitRepository", "flux-system", "flux-system", "git-uid", "main@sha1:b"),
			wantTrace: "main@sha1:b",
			wantSpan:  spanKey("git-uid", "main@sha1:b"),
		},
		{
			name: "mutually managed Kustomizations terminate",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "app", "git-uid", managedBy("flux-system", "a"), nil, nil),
				kustomizationObject("flux-system", "a", "a-uid", "main@sha1:a", managedBy("flux-system", "b")),
				kustomizationObject("flux-system", "b", "b-uid", "main@sha1:b", managedBy("flux-system", "a")),
			},
			event:      event("GitRepository", "flux-system", "app", "git-uid", "main@sha1:c"),
			wantTrace:  "main@sha1:b",
			wantSpan:   spanKey("git-uid", "main@sha1:c"),
			wantParent: spanKey("a-uid", "main@sha1:a"),
		},
		{
			name: "self-managed Kustomization is parented to its source",
			objects: []client.Object{
				fluxObject(kustomizeAPIVersion, "Kustomization", "flux-system", "flux-system", "ks-uid", managedBy("flux-system", "flux-system"),
					map[string]any{"sourceRef": map[string]any{"kind": "GitRepository", "name": "flux-system"}},
					map[string]any{"lastAppliedRevision": "main@sha1:a"}),
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "flux-system", "git-uid", nil, nil, nil),
			},
			event:      event("Kustomization", "flux-system", "flux-system", "ks-uid", "main@sha1:a"),
			wantTrace:  "main@sha1:a",
			wantSpan:   spanKey("ks-uid", "main@sha1:a"),
			wantParent: spanKey("git-uid", "main@sha1:a"),
		},
		{
			name: "Kustomization with a source reference uses its API version",
			objects: []client.Object{
				fluxObject(kustomizeAPIVersion, "Kustomization", "flux-system", "apps", "ks-uid", nil,
					map[string]any{"sourceRef": map[string]any{
						"apiVersion": "source.toolkit.fluxcd.io/v1beta2", "kind": "OCIRepository", "name": "apps"}},
					nil),
				fluxObject("source.toolkit.fluxcd.io/v1beta2", "OCIRepository", "flux-system", "apps", "oci-uid", nil, nil, nil),
			},
			event:      event("Kustomization", "flux-system", "apps", "ks-uid", "sha256:d"),
			wantTrace:  "sha256:d",
			wantSpan:   spanKey("ks-uid", "sha256:d"),
			wantParent: spanKey("oci-uid", "sha256:d"),
		},
		{
			name: "HelmRelease with chart template is parented to the generated HelmChart",
			objects: []client.Object{
				fluxObject("helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", "podinfo", "hr-uid", nil,
					map[string]any{"chart": map[string]any{"spec": map[string]any{
						"chart": "podinfo",
						"sourceRef": map[string]any{
							"kind": "HelmRepository", "name": "podinfo", "namespace": "charts"},
					}}},
					map[string]any{"helmChart": "charts/apps-podinfo"}),
				fluxObject(sourceAPIVersion, "HelmChart", "charts", "apps-podinfo", "chart-uid", nil, nil, nil),
				// A HelmChart named after the HelmRepository must not be picked.
				fluxObject(sourceAPIVersion, "HelmChart", "charts", "podinfo", "wrong-uid", nil, nil, nil),
			},
			event:      event("HelmRelease", "apps", "podinfo", "hr-uid", "6.0.0"),
			wantTrace:  "6.0.0",
			wantSpan:   spanKey("hr-uid", "6.0.0"),
			wantParent: spanKey("chart-uid", "6.0.0"),
		},
		{
			name: "HelmRelease with chart template and no status derives the HelmChart name",
			objects: []client.Object{
				fluxObject("helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", "podinfo", "hr-uid", nil,
					map[string]any{"chart": map[string]any{"spec": map[string]any{
						"chart":     "podinfo",
						"sourceRef": map[string]any{"kind": "HelmRepository", "name": "podinfo"},
					}}}, nil),
				fluxObject(sourceAPIVersion, "HelmChart", "apps", "apps-podinfo", "chart-uid", nil, nil, nil),
			},
			event:      event("HelmRelease", "apps", "podinfo", "hr-uid", "6.0.0"),
			wantTrace:  "6.0.0",
			wantSpan:   spanKey("hr-uid", "6.0.0"),
			wantParent: spanKey("chart-uid", "6.0.0"),
		},
		{
			name: "HelmRelease with chartRef is parented to the referenced source",
			objects: []client.Object{
				fluxObject("helm.toolkit.fluxcd.io/v2", "HelmRelease", "apps", "podinfo", "hr-uid", nil,
					map[string]any{"chartRef": map[string]any{"kind": "OCIRepository", "name": "podinfo"}}, nil),
				fluxObject(sourceAPIVersion, "OCIRepository", "apps", "podinfo", "oci-uid", nil, nil, nil),
			},
			event:      event("HelmRelease", "apps", "podinfo", "hr-uid", "6.0.0"),
			wantTrace:  "6.0.0",
			wantSpan:   spanKey("hr-uid", "6.0.0"),
			wantParent: spanKey("oci-uid", "6.0.0"),
		},
		{
			name: "event with related object uses its UID as parent",
			event: func() eventv1.Event {
				e := event("HelmRelease", "apps", "webapp", "hr-uid", "1.0.0")
				e.RelatedObject = &corev1.ObjectReference{
					APIVersion: sourceAPIVersion,
					Kind:       "GitRepository",
					Namespace:  "apps",
					Name:       "webapp",
					UID:        "related-uid",
				}
				return e
			}(),
			wantTrace:  "1.0.0",
			wantSpan:   spanKey("hr-uid", "1.0.0"),
			wantParent: spanKey("related-uid", "1.0.0"),
		},
		{
			name: "OCI digest metadata is used as revision without a revision key",
			event: func() eventv1.Event {
				e := event("OCIRepository", "apps", "oci", "oci-uid", "")
				e.Metadata["oci-digest"] = "sha256:abc"
				e.Metadata["app-version"] = "1.2.3"
				return e
			}(),
			wantTrace: "1.2.3@sha256:abc",
			wantSpan:  spanKey("oci-uid", "1.2.3@sha256:abc"),
		},
		{
			name:  "event without revision is not grouped with others",
			event: event("GitRepository", "apps", "app", "git-uid", ""),
		},
		{
			name: "Kustomization without revision is not part of the chain",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "app", "git-uid", managedBy("flux-system", "apps"), nil, nil),
				kustomizationObject("flux-system", "apps", "apps-uid", "", nil),
			},
			event:     event("GitRepository", "flux-system", "app", "git-uid", "main@sha1:c"),
			wantTrace: "main@sha1:c",
			wantSpan:  spanKey("git-uid", "main@sha1:c"),
		},
		{
			name: "error event has the deterministic span ID",
			event: func() eventv1.Event {
				e := event("GitRepository", "apps", "app", "git-uid", "main@sha1:c")
				e.Severity = eventv1.EventSeverityError
				return e
			}(),
			wantTrace: "main@sha1:c",
			wantSpan:  spanKey("git-uid", "main@sha1:c"),
		},
		{
			name:      "event without UID derives the span ID from the object name",
			event:     event("GitRepository", "apps", "app", "", "main@sha1:c"),
			wantTrace: "main@sha1:c",
			wantSpan:  spanKey("GitRepository/apps/app", "main@sha1:c"),
		},
		{
			name:                 "cross-namespace lookups are skipped when blocked",
			alertNamespace:       "apps",
			noCrossNamespaceRefs: true,
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "apps", "app", "git-uid", managedBy("flux-system", "apps"), nil, nil),
				kustomizationObject("flux-system", "apps", "apps-uid", "main@sha1:a", nil),
			},
			event:     event("GitRepository", "apps", "app", "git-uid", "main@sha1:c"),
			wantTrace: "main@sha1:c",
			wantSpan:  spanKey("git-uid", "main@sha1:c"),
		},
		{
			name:           "cross-namespace lookups are followed when allowed",
			alertNamespace: "apps",
			objects: []client.Object{
				fluxObject(sourceAPIVersion, "GitRepository", "apps", "app", "git-uid", managedBy("flux-system", "apps"), nil, nil),
				kustomizationObject("flux-system", "apps", "apps-uid", "main@sha1:a", nil),
			},
			event:      event("GitRepository", "apps", "app", "git-uid", "main@sha1:c"),
			wantTrace:  "main@sha1:a",
			wantSpan:   spanKey("git-uid", "main@sha1:c"),
			wantParent: spanKey("apps-uid", "main@sha1:a"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ts, collector := newOTLPCollector(t)

			alertNamespace := tt.alertNamespace
			if alertNamespace == "" {
				alertNamespace = "test-namespace"
			}
			ctx := context.Background()
			reader := fake.NewClientBuilder().
				WithScheme(runtime.NewScheme()).
				WithObjects(tt.objects...).
				Build()
			tracer := newTestTracer(g, &notifierOptions{
				URL: ts.URL,
				AlertMetadata: metav1.ObjectMeta{
					Name:      "test-alert",
					Namespace: alertNamespace,
					UID:       alertUID,
				},
				APIReader:            reader,
				NoCrossNamespaceRefs: tt.noCrossNamespaceRefs,
			})

			g.Expect(tracer.Post(ctx, tt.event)).To(Succeed())
			span := collector.last(g)

			if tt.wantTrace != "" {
				g.Expect(span.TraceId).To(Equal(traceKey(tt.wantTrace)))
			} else {
				g.Expect(span.TraceId).To(HaveLen(16))
				g.Expect(span.TraceId).ToNot(Equal(make([]byte, 16)))
			}
			if tt.wantSpan != nil {
				g.Expect(span.SpanId).To(Equal(tt.wantSpan))
			} else {
				g.Expect(span.SpanId).To(HaveLen(8))
				g.Expect(span.SpanId).ToNot(Equal(make([]byte, 8)))
			}
			if tt.wantParent != nil {
				g.Expect(span.ParentSpanId).To(Equal(tt.wantParent))
			} else {
				g.Expect(span.ParentSpanId).To(BeEmpty())
			}
			g.Expect(span.Name).To(Equal(fmt.Sprintf("%s: %s/%s", tt.event.InvolvedObject.Kind,
				tt.event.InvolvedObject.Namespace, tt.event.InvolvedObject.Name)))
		})
	}
}

func TestOTEL_Post_uniqueIDs(t *testing.T) {
	g := NewWithT(t)
	ts, collector := newOTLPCollector(t)
	ctx := context.Background()

	// The tracer's exporter is shut down by Post, as notifiers are created
	// for each dispatched event.
	post := func(e eventv1.Event) *tracepb.Span {
		tracer := newTestTracer(g, &notifierOptions{
			URL: ts.URL,
			AlertMetadata: metav1.ObjectMeta{
				Name: "test-alert", Namespace: "test-namespace", UID: "test-alert-uid",
			},
		})
		g.Expect(tracer.Post(ctx, e)).To(Succeed())
		return collector.last(g)
	}

	e := testEvent()
	e.InvolvedObject.UID = "git-uid"
	e.Metadata["revision"] = "main@sha1:a"
	errEvent := e
	errEvent.Severity = eventv1.EventSeverityError

	// Events of the same object and revision share the span ID, whatever
	// their severity.
	want := spanIDBytes("git-uid", "main@sha1:a")
	g.Expect(post(errEvent).SpanId).To(Equal(want))
	g.Expect(post(e).SpanId).To(Equal(want))

	// Events without a revision get unrelated traces.
	noRev := testEvent()
	g.Expect(post(noRev).TraceId).ToNot(Equal(post(noRev).TraceId))
}

func spanIDBytes(uid, revision string) []byte {
	id := newSpanID(uid, revision)
	return id[:]
}

func TestResolver_getKustomizationChain_depthLimit(t *testing.T) {
	g := NewWithT(t)

	// A chain longer than the limit, where each Kustomization is managed by the next.
	const length = maxKustomizationDepth + 5
	objects := []client.Object{
		fluxObject(sourceAPIVersion, "GitRepository", "flux-system", "app", "git-uid", managedBy("flux-system", "ks-0"), nil, nil),
	}
	for i := 0; i < length; i++ {
		objects = append(objects, kustomizationObject("flux-system", fmt.Sprintf("ks-%d", i),
			fmt.Sprintf("uid-%d", i), fmt.Sprintf("rev-%d", i), managedBy("flux-system", fmt.Sprintf("ks-%d", i+1))))
	}
	r := &resolver{
		reader: fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(objects...).Build(),
		logger: logr.Discard(),
	}

	chain := r.getKustomizationChain(context.Background(), corev1.ObjectReference{
		APIVersion: sourceAPIVersion, Kind: "GitRepository", Namespace: "flux-system", Name: "app",
	})
	g.Expect(chain).To(HaveLen(maxKustomizationDepth))
	g.Expect(chain[0].uid).To(Equal("uid-0"))
}

func TestGetRevision(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]string
		want     string
	}{
		{name: "no revision", metadata: map[string]string{"foo": "bar"}, want: ""},
		{name: "revision", metadata: map[string]string{"revision": "main@sha1:a"}, want: "main@sha1:a"},
		{
			name:     "OCI metadata without revision key",
			metadata: map[string]string{"oci-digest": "sha256:abc", "app-version": "1.2.3"},
			want:     "1.2.3@sha256:abc",
		},
		{
			name:     "OCI metadata overrides revision",
			metadata: map[string]string{"revision": "latest@sha256:abc", "oci-digest": "sha256:abc", "app-version": "1.2.3"},
			want:     "1.2.3@sha256:abc",
		},
		{
			name:     "source revision takes precedence",
			metadata: map[string]string{"revision": "a", "oci-digest": "sha256:abc", "app-version": "1.2.3", "source-revision": "b"},
			want:     "b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(getRevision(eventv1.Event{Metadata: tt.metadata})).To(Equal(tt.want))
		})
	}
}

// newTestTracer returns an OTLP tracer for the given options.
func newTestTracer(g *WithT, opts *notifierOptions) *OTLPTracer {
	n, err := NewOTEL(context.Background(), opts)
	g.Expect(err).ToNot(HaveOccurred())
	return n.(*OTLPTracer)
}

func TestOTEL_Authorization(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	tests := []struct {
		name       string
		headers    map[string]string
		username   string
		password   string
		wantAuth   string
		wantHeader map[string]string
	}{
		{
			name:     "basic auth without headers",
			username: "user",
			password: "pass",
			wantAuth: basic,
		},
		{
			name:     "bearer token without headers",
			password: "token",
			wantAuth: "Bearer token",
		},
		{
			name:       "basic auth with custom headers",
			headers:    map[string]string{"X-Custom": "value"},
			username:   "user",
			password:   "pass",
			wantAuth:   basic,
			wantHeader: map[string]string{"X-Custom": "value"},
		},
		{
			name:     "explicit Authorization header takes precedence",
			headers:  map[string]string{"Authorization": "Custom abc"},
			username: "user",
			password: "pass",
			wantAuth: "Custom abc",
		},
		{
			name:       "no credentials",
			headers:    map[string]string{"X-Custom": "value"},
			wantAuth:   "",
			wantHeader: map[string]string{"X-Custom": "value"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			requests := make(chan http.Header, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Header.Clone()
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			var headersCopy map[string]string
			if tt.headers != nil {
				headersCopy = maps.Clone(tt.headers)
			}

			ctx := context.Background()
			n, err := NewOTEL(ctx, &notifierOptions{
				URL:           ts.URL,
				Headers:       tt.headers,
				Username:      tt.username,
				Token:         tt.password,
				AlertMetadata: metav1.ObjectMeta{Name: "alert", Namespace: "default"},
			})
			g.Expect(err).ToNot(HaveOccurred())
			tracer := n.(*OTLPTracer)
			defer tracer.tracerExporter.Shutdown(context.Background())

			g.Expect(tracer.Post(ctx, testEvent())).To(Succeed())

			var got http.Header
			g.Eventually(requests, 5*time.Second).Should(Receive(&got))
			g.Expect(got.Get("Authorization")).To(Equal(tt.wantAuth))
			for k, v := range tt.wantHeader {
				g.Expect(got.Get(k)).To(Equal(v))
			}
			// The caller's headers map must not be modified.
			g.Expect(tt.headers).To(Equal(headersCopy))
		})
	}
}

func TestOTEL_ProxyCredentials(t *testing.T) {
	g := NewWithT(t)
	type proxyRequest struct {
		url       string
		proxyAuth string
		auth      string
	}
	requests := make(chan proxyRequest, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- proxyRequest{
			url:       r.URL.String(),
			proxyAuth: r.Header.Get("Proxy-Authorization"),
			auth:      r.Header.Get("Authorization"),
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	proxyURL := parseProxyURL(t, proxy.URL)
	proxyURL.User = url.UserPassword("proxy-user", "proxy-pass")
	original := proxyURL.String()

	ctx := context.Background()
	n, err := NewOTEL(ctx, &notifierOptions{
		URL:           "http://collector.invalid/v1/traces",
		ProxyURL:      proxyURL,
		Username:      "user",
		Token:         "pass",
		AlertMetadata: metav1.ObjectMeta{Name: "alert", Namespace: "default"},
	})
	g.Expect(err).ToNot(HaveOccurred())
	tracer := n.(*OTLPTracer)
	defer tracer.tracerExporter.Shutdown(context.Background())

	g.Expect(tracer.Post(ctx, testEvent())).To(Succeed())

	var got proxyRequest
	g.Eventually(requests, 5*time.Second).Should(Receive(&got))
	g.Expect(got.url).To(Equal("http://collector.invalid/v1/traces"))
	// The proxy receives the credentials from the proxy secret.
	g.Expect(got.proxyAuth).To(Equal("Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-pass"))))
	// The collector credentials are sent only in the Authorization header.
	g.Expect(got.auth).To(Equal("Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))))
	g.Expect(proxyURL.String()).To(Equal(original))
}
