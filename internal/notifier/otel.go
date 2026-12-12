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
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"

	apiv1 "github.com/fluxcd/notification-controller/api/v1"
)

const (
	// maxKustomizationDepth bounds the Kustomizations followed upwards through
	// the managed-by labels, on top of the cycle detection.
	maxKustomizationDepth = 10

	kustomizeNameLabel      = "kustomize.toolkit.fluxcd.io/name"
	kustomizeNamespaceLabel = "kustomize.toolkit.fluxcd.io/namespace"

	sourceAPIVersion    = "source.toolkit.fluxcd.io/v1"
	kustomizeAPIVersion = "kustomize.toolkit.fluxcd.io/v1"
)

// errNamespaceNotAllowed is returned when a lookup targets a namespace other
// than the Alert's one while cross-namespace references are blocked.
var errNamespaceNotAllowed = errors.New("cross-namespace references are blocked")

// OTLPTracer sends Flux events to an OTLP collector as spans.
type OTLPTracer struct {
	tracerExporter *otlptrace.Exporter
	transport      *http.Transport
	AlertMetadata  metav1.ObjectMeta
	// reader is a live (uncached) reader, so that looking up objects of
	// arbitrary kinds does not start cluster-wide informers. When nil, spans
	// are only linked to the parents carried by the events.
	reader client.Reader
	// noCrossNamespaceRefs restricts the reads to the namespace of the Alert.
	noCrossNamespaceRefs bool
}

func NewOTEL(ctx context.Context, opts *notifierOptions) (Interface, error) {
	transport := newTransport(opts.ProxyURL, opts.TLSConfig)
	// Set up OTLP exporter options
	httpOptions := []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL(opts.URL),
		otlptracehttp.WithHTTPClient(&http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		}),
	}

	// Copy the headers so the caller's map is not modified.
	reqHeaders := make(map[string]string, len(opts.Headers)+1)
	maps.Copy(reqHeaders, opts.Headers)

	// Add the collector authentication header, unless one is already set.
	// If username is not set, password is considered as token.
	password := opts.Token
	if password == "" {
		password = opts.Password
	}
	if reqHeaders["Authorization"] == "" && password != "" {
		if opts.Username == "" {
			reqHeaders["Authorization"] = "Bearer " + password
		} else {
			auth := base64.StdEncoding.EncodeToString([]byte(opts.Username + ":" + password))
			reqHeaders["Authorization"] = "Basic " + auth
		}
	}

	if len(reqHeaders) > 0 {
		httpOptions = append(httpOptions, otlptracehttp.WithHeaders(reqHeaders))
	}

	exporter, err := otlptracehttp.New(ctx, httpOptions...)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}

	log.FromContext(ctx).V(1).Info("Successfully created OTEL tracerExporter")
	return &OTLPTracer{
		tracerExporter:       exporter,
		transport:            transport,
		AlertMetadata:        opts.AlertMetadata,
		reader:               opts.APIReader,
		noCrossNamespaceRefs: opts.NoCrossNamespaceRefs,
	}, nil
}

// Post implements the notifier.Interface.
//
// Each event is exported as a single span. The spans of a revision flow share
// a trace ID derived from the Alert UID and the root revision, and a span is
// parented to the span of its parent object, whose ID is derived from the
// object UID and revision.
func (t *OTLPTracer) Post(ctx context.Context, event eventv1.Event) error {
	defer t.transport.CloseIdleConnections()
	shutdown := t.tracerExporter.Shutdown
	defer func() {
		// Cleanup must still run when the notification context has expired.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if shutdownErr := shutdown(shutdownCtx); shutdownErr != nil {
			log.FromContext(ctx).V(1).Info("Failed to shut down OTEL tracer", "error", shutdownErr)
		}
	}()

	logger := log.FromContext(ctx).V(1).WithValues(
		"event", event.Reason,
		"object", fmt.Sprintf("%s/%s/%s", event.InvolvedObject.Kind, event.InvolvedObject.Namespace, event.InvolvedObject.Name),
		"severity", event.Severity,
	)
	logger.Info("OTEL Post function called")

	alert := t.AlertMetadata

	// Skip if it's HelmRepository kind object (no considered as main source for tracing)
	if event.InvolvedObject.Kind == "HelmRepository" {
		logger.Info("OTEL notification skipped", "alert", alert.Name)
		return nil
	}

	r := &resolver{reader: t.reader, logger: logger}
	if t.noCrossNamespaceRefs {
		r.namespace = alert.Namespace
	}

	eventRevision := getRevision(event)
	revision, parentUID, parentRevision := r.resolveHierarchy(ctx, event, eventRevision)

	logger.Info("Generating trace IDs", "alertUID", string(alert.UID), "revision", revision)

	// Without a revision there is nothing to correlate the event with, so
	// the IDs are left to the SDK, which gives the event a trace of its own
	// rather than grouping it with unrelated events.
	var idGen sdktrace.IDGenerator
	spanCtx := ctx
	if revision != "" {
		traceID := newTraceID(string(alert.UID), revision)

		// The span of an object at a given revision is the one its children
		// link to, so it needs a predictable ID. Events of the same object
		// and revision therefore share the span ID.
		spanRevision := eventRevision
		if spanRevision == "" {
			spanRevision = revision
		}
		idGen = &idGenerator{traceID: traceID, spanID: newSpanID(objectKey(event.InvolvedObject), spanRevision)}

		if parentUID != "" && parentRevision != "" {
			spanCtx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    traceID,
				SpanID:     newSpanID(parentUID, parentRevision),
				TraceFlags: trace.FlagsSampled,
				Remote:     true,
			}))
		}
	}

	tp := t.createProvider(alert, idGen)
	shutdown = tp.Shutdown

	// Create single span with proper attributes
	span := processSpan(tp, spanCtx, event)
	// Set status based on event severity
	if event.Severity == eventv1.EventSeverityError {
		span.SetStatus(codes.Error, event.Message)
	} else {
		span.SetStatus(codes.Ok, event.Message)
	}

	span.End()
	if err := tp.ForceFlush(ctx); err != nil {
		return fmt.Errorf("failed to flush OTEL trace: %w", err)
	}

	serviceName := fmt.Sprintf("%s: %s/%s", apiv1.AlertKind, alert.Namespace, alert.Name)
	logger.Info("Successfully sent trace to OTLP endpoint",
		"alert", serviceName,
	)

	return nil
}

// createProvider creates a TracerProvider. A nil idGen leaves the ID generation
// to the SDK, which uses random IDs.
func (t *OTLPTracer) createProvider(alert metav1.ObjectMeta, idGen sdktrace.IDGenerator) *sdktrace.TracerProvider {
	opts := []sdktrace.TracerProviderOption{
		// Explicit queue, batch size and delay settings keep the single span
		// buffered until ForceFlush, which returns export errors to Post,
		// regardless of the corresponding OTEL_BSP_* environment variables.
		sdktrace.WithBatcher(t.tracerExporter,
			sdktrace.WithMaxQueueSize(2),
			sdktrace.WithMaxExportBatchSize(2),
			sdktrace.WithBatchTimeout(math.MaxInt64),
		),
		sdktrace.WithResource(
			resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.ServiceName(fmt.Sprintf("%s/%s", alert.GetNamespace(), alert.GetName())),
				semconv.ServiceNamespace(alert.GetNamespace()),
				semconv.ServiceInstanceID(string(alert.GetUID())),
			),
		),
	}
	if idGen != nil {
		opts = append(opts, sdktrace.WithIDGenerator(idGen))
	}
	return sdktrace.NewTracerProvider(opts...)
}

// idGenerator is a sdktrace.IDGenerator that hands out the IDs computed for a
// single event. The SDK only asks for the trace ID of root spans, otherwise it
// takes it from the parent span context.
type idGenerator struct {
	traceID trace.TraceID
	spanID  trace.SpanID
}

// NewIDs implements sdktrace.IDGenerator.
func (g *idGenerator) NewIDs(context.Context) (trace.TraceID, trace.SpanID) {
	return g.traceID, g.spanID
}

// NewSpanID implements sdktrace.IDGenerator.
func (g *idGenerator) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	return g.spanID
}

// kustomization holds the data of a Kustomization the traced object is
// managed by.
type kustomization struct {
	uid      string
	revision string
	// sourceRef is the source the Kustomization reconciles, with its
	// namespace defaulted to the Kustomization's one.
	sourceRef corev1.ObjectReference
}

// consumes returns true if the Kustomization reconciles the referenced object.
func (k kustomization) consumes(ref corev1.ObjectReference) bool {
	return k.sourceRef.Kind == ref.Kind &&
		k.sourceRef.Name == ref.Name &&
		k.sourceRef.Namespace == ref.Namespace
}

// resolver reads Flux objects to work out where an event sits in the Flux
// object hierarchy.
type resolver struct {
	// reader performs the reads, nil disables them.
	reader client.Reader
	// namespace, when not empty, is the only namespace that can be read.
	namespace string
	logger    logr.Logger
}

// resolveHierarchy returns the revision identifying the trace the event
// belongs to, and the UID and revision of the object whose span is the parent
// of the event's span. The parent is empty when the event is at the root of the
// hierarchy or when it can't be resolved.
func (r *resolver) resolveHierarchy(ctx context.Context, event eventv1.Event, eventRevision string) (revision, parentUID, parentRevision string) {
	kind := event.InvolvedObject.Kind
	revision, parentRevision = eventRevision, eventRevision

	// Check if the object is part of a Kustomization
	chain := r.getKustomizationChain(ctx, event.InvolvedObject)
	if len(chain) == 0 {
		if !isSource(kind) {
			// Not under a Kustomization: parent is the object's source.
			parentUID = r.collectParentUID(ctx, event)
		}
		return revision, parentUID, parentRevision
	}

	// A source managed by a Kustomization that reconciles that very source,
	// as in the flux bootstrap topology, is the root of its own revision.
	// Following the Kustomization would place the source in the trace of the
	// Kustomization's previous revision, apart from the Kustomization span
	// that is its child.
	if isSource(kind) {
		for _, k := range chain {
			if k.consumes(event.InvolvedObject) {
				return eventRevision, "", eventRevision
			}
		}
	}

	// Object is under a Kustomization, the root one defines the trace.
	root := chain[len(chain)-1]
	revision = root.revision

	switch {
	case isSource(kind):
		// Source: parent is immediate Kustomization
		parentUID = chain[0].uid
		parentRevision = chain[0].revision
	case eventRevision == revision:
		// Non-source: parent is root Kustomization
		parentUID = root.uid
	default:
		// Non-source with different revision: use object's direct source
		parentUID = r.collectParentUID(ctx, event)
	}
	return revision, parentUID, parentRevision
}

// collectParentUID resolves the UID of the event's parent object. The
// RelatedObject of the event is preferred, and its UID is used as is when set.
// Otherwise the parent is read from the cluster, from the spec of the involved
// object.
func (r *resolver) collectParentUID(ctx context.Context, event eventv1.Event) string {
	ref, ok := corev1.ObjectReference{}, false
	if related := event.RelatedObject; related != nil {
		if related.UID != "" {
			return string(related.UID)
		}
		ref, ok = *related, true
		if ref.Namespace == "" {
			ref.Namespace = event.InvolvedObject.Namespace
		}
	} else {
		obj := &unstructured.Unstructured{}
		if err := r.get(ctx, event.InvolvedObject, obj); err != nil {
			r.logger.Info("Failed to get involved object", "error", err.Error())
			return ""
		}
		ref, ok = parentRefFromSpec(obj)
	}
	// HelmRepository objects are not traced, so they can't be parents.
	if !ok || ref.Kind == "HelmRepository" {
		return ""
	}

	meta := &metav1.PartialObjectMetadata{}
	if err := r.get(ctx, ref, meta); err != nil {
		r.logger.Info("Failed to get parent object", "kind", ref.Kind, "name", ref.Name,
			"namespace", ref.Namespace, "error", err.Error())
		return ""
	}
	return string(meta.GetUID())
}

// parentRefFromSpec returns the reference to the object the given Flux object
// is built from: the chart of a HelmRelease, or the source of a Kustomization.
func parentRefFromSpec(obj *unstructured.Unstructured) (corev1.ObjectReference, bool) {
	if m, found, _ := unstructured.NestedMap(obj.Object, "spec", "chartRef"); found {
		return refFromMap(m, obj.GetNamespace())
	}
	// The HelmChart generated from spec.chart is named <hr-namespace>-<hr-name>
	// and lives in the namespace of the chart's sourceRef.
	if _, found, _ := unstructured.NestedMap(obj.Object, "spec", "chart", "spec"); found {
		namespace, _, _ := unstructured.NestedString(obj.Object, "spec", "chart", "spec", "sourceRef", "namespace")
		if namespace == "" {
			namespace = obj.GetNamespace()
		}
		return corev1.ObjectReference{
			APIVersion: sourceAPIVersion,
			Kind:       "HelmChart",
			Namespace:  namespace,
			Name:       obj.GetNamespace() + "-" + obj.GetName(),
		}, true
	}
	if m, found, _ := unstructured.NestedMap(obj.Object, "spec", "sourceRef"); found {
		return refFromMap(m, obj.GetNamespace())
	}
	return corev1.ObjectReference{}, false
}

// refFromMap builds an object reference out of a reference found in the spec
// of a Flux object, which may omit the namespace and the API version.
func refFromMap(m map[string]any, defaultNamespace string) (corev1.ObjectReference, bool) {
	ref := corev1.ObjectReference{APIVersion: sourceAPIVersion, Namespace: defaultNamespace}
	ref.Kind, _ = m["kind"].(string)
	ref.Name, _ = m["name"].(string)
	if v, _ := m["namespace"].(string); v != "" {
		ref.Namespace = v
	}
	if v, _ := m["apiVersion"].(string); v != "" {
		ref.APIVersion = v
	}
	return ref, ref.Kind != "" && ref.Name != ""
}

// getKustomizationChain follows the kustomize.toolkit.fluxcd.io labels
// upwards and returns the Kustomizations the object is managed by, starting
// with the immediate one and ending with the root one. The walk stops at
// the first Kustomization that was already visited (e.g. the one managing
// itself), at the depth limit, or when a Kustomization can't be read or has
// no revision, in which case the chain gathered so far is returned.
func (r *resolver) getKustomizationChain(ctx context.Context, objRef corev1.ObjectReference) []kustomization {
	visited := map[string]struct{}{}
	if objRef.Kind == "Kustomization" {
		visited[objRef.Namespace+"/"+objRef.Name] = struct{}{}
	}

	meta := &metav1.PartialObjectMetadata{}
	if err := r.get(ctx, objRef, meta); err != nil {
		r.logger.Info("Failed to get object metadata", "error", err.Error())
		return nil
	}
	labels := meta.GetLabels()

	var chain []kustomization
	for len(chain) < maxKustomizationDepth {
		name, namespace := labels[kustomizeNameLabel], labels[kustomizeNamespaceLabel]
		if name == "" || namespace == "" {
			break
		}
		key := namespace + "/" + name
		if _, ok := visited[key]; ok {
			break
		}
		visited[key] = struct{}{}

		kust := &unstructured.Unstructured{}
		if err := r.get(ctx, corev1.ObjectReference{
			APIVersion: kustomizeAPIVersion,
			Kind:       "Kustomization",
			Name:       name,
			Namespace:  namespace,
		}, kust); err != nil {
			r.logger.Info("Failed to get Kustomization", "kustomization", key, "error", err.Error())
			break
		}

		revision := extractRevision(kust)
		if revision == "" {
			r.logger.Info("Kustomization has no revision", "kustomization", key)
			break
		}
		k := kustomization{uid: string(kust.GetUID()), revision: revision}
		if ref, ok := parentRefFromSpec(kust); ok {
			k.sourceRef = ref
		}
		chain = append(chain, k)
		r.logger.Info("Got parent Kustomization", "kustomization", key, "revision", revision)

		labels = kust.GetLabels()
	}

	return chain
}

// get reads the referenced object into obj, unless its namespace can't be read.
func (r *resolver) get(ctx context.Context, ref corev1.ObjectReference, obj client.Object) error {
	if r.reader == nil {
		return errors.New("no reader configured")
	}
	if r.namespace != "" && ref.Namespace != r.namespace {
		return fmt.Errorf("namespace %q: %w", ref.Namespace, errNamespaceNotAllowed)
	}
	obj.GetObjectKind().SetGroupVersionKind(schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind))
	return r.reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, obj)
}

// extractRevision returns the revision of the given object, or an empty
// string if it has none.
func extractRevision(obj *unstructured.Unstructured) string {
	if rev, found, _ := unstructured.NestedString(obj.Object, "status", "lastAppliedRevision"); found {
		return rev
	}
	if rev, found, _ := unstructured.NestedString(obj.Object, "status", "artifact", "revision"); found {
		return rev
	}
	return ""
}

func processSpan(tracerProvider *sdktrace.TracerProvider, ctx context.Context, event eventv1.Event) trace.Span {
	// Build span attributes including metadata
	eventAttrs := []attribute.KeyValue{
		attribute.String("object.uid", string(event.InvolvedObject.UID)),
		attribute.String("object.kind", event.InvolvedObject.Kind),
		attribute.String("object.name", event.InvolvedObject.Name),
		attribute.String("object.namespace", event.InvolvedObject.Namespace),
	}

	// Add event metadata as span attributes
	for k, v := range event.Metadata {
		eventAttrs = append(eventAttrs, attribute.String(k, v))
	}

	// Create tracer and start tracing
	spanName := fmt.Sprintf("%s: %s/%s", event.InvolvedObject.Kind, event.InvolvedObject.Namespace, event.InvolvedObject.Name)
	tracer := tracerProvider.Tracer("flux:notification-controller")
	_, span := tracer.Start(ctx, spanName,
		trace.WithAttributes(eventAttrs...),
		trace.WithTimestamp(event.Timestamp.Time))

	return span
}

// getRevision builds the revision ID based on the event metadata. It returns
// an empty string if the event carries no revision.
func getRevision(event eventv1.Event) string {
	revision, _ := event.GetRevision()

	// OCIRepositories does populate the following metadata
	// which it's the same revision as some other sources
	// <app-version>@<oci-digest> -> <version>@<algorithm>:<checksum>
	ociDigest, hasOCI := event.Metadata["oci-digest"]
	appVersion, hasApp := event.Metadata["app-version"]

	if rev, hasRev := event.Metadata["source-revision"]; hasRev {
		revision = rev
	} else if hasOCI && hasApp {
		revision = appVersion + "@" + ociDigest
	}
	return revision
}

// generateID generates IDs based on: UID + revision
func generateID(UID string, revision string) []byte {
	input := fmt.Sprintf("%s:%s", UID, revision)
	hash := sha256.Sum256([]byte(input))
	return hash[:]
}

// newTraceID returns the trace ID shared by the events of an Alert that
// stem from the same root revision.
func newTraceID(alertUID, revision string) trace.TraceID {
	var id trace.TraceID
	copy(id[:], generateID(alertUID, revision))
	return id
}

// newSpanID returns the span ID of an object at a given revision.
func newSpanID(objectUID, revision string) trace.SpanID {
	var id trace.SpanID
	copy(id[:], generateID(objectUID, revision))
	return id
}

// objectKey returns the identifier of the object used to derive its span ID:
// its UID, or its kind and namespaced name when the UID is not known.
func objectKey(ref corev1.ObjectReference) string {
	if ref.UID != "" {
		return string(ref.UID)
	}
	return fmt.Sprintf("%s/%s/%s", ref.Kind, ref.Namespace, ref.Name)
}

// Discriminates if an object kind is a source
func isSource(kind string) bool {
	sourceKinds := []string{"GitRepository", "HelmChart", "OCIRepository", "Bucket", "ExternalArtifact"}
	return slices.Contains(sourceKinds, kind)
}
