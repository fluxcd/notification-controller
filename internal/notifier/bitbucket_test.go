/*
Copyright 2020 The Flux authors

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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/fluxcd/notification-controller/api/v1"
	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

func TestBitbucketProviderTimeout(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			g := NewWithT(t)
			cancelled := make(chan struct{}, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				if r.Method != method {
					w.WriteHeader(http.StatusNotFound)
					_, err := io.WriteString(w, "{}")
					if err != nil {
						t.Error(err)
					}
					return
				}
				select {
				case <-r.Context().Done():
					cancelled <- struct{}{}
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			n, err := New(t.Context(), apiv1.BitbucketProvider,
				WithURL("https://bitbucket.org/foo/bar"),
				WithToken("user:password"),
				WithCommitStatus("status"),
				WithTimeout(200*time.Millisecond),
			)
			g.Expect(err).ToNot(HaveOccurred())
			b := n.(*Bitbucket)
			g.Expect(b.Client.HttpClient.Timeout).To(Equal(200 * time.Millisecond))
			b.Client.SetApiBaseURL(*parseProxyURL(t, server.URL+"/2.0"))
			defer b.Client.HttpClient.CloseIdleConnections()
			event := testEvent()
			event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:69b59063470310ebbd88a9156325322a124e55a3"
			done := make(chan error, 1)
			go func() { done <- b.Post(t.Context(), event) }()
			var postErr error
			g.Eventually(done, "2s").Should(Receive(&postErr))
			g.Expect(postErr).To(MatchError(ContainSubstring("Client.Timeout")))
			var urlErr *url.Error
			g.Expect(errors.As(postErr, &urlErr)).To(BeTrue())
			g.Expect(urlErr.Timeout()).To(BeTrue())
			g.Eventually(cancelled, "2s").Should(Receive())
		})
	}
}

func TestBitbucketProxyTransport(t *testing.T) {
	for _, withTLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("TLS=%t", withTLS), func(t *testing.T) {
			g := NewWithT(t)
			proxyURL := parseProxyURL(t, "http://proxy.invalid:8080")
			var tlsConfig *tls.Config
			if withTLS {
				tlsConfig = &tls.Config{RootCAs: x509.NewCertPool()}
			}
			n, err := New(t.Context(), apiv1.BitbucketProvider,
				WithURL("https://bitbucket.org/foo/bar"),
				WithToken("test-token"),
				WithCommitStatus("test-status"),
				WithProxyURL(proxyURL),
				WithTLSConfig(tlsConfig),
			)
			g.Expect(err).ToNot(HaveOccurred())
			transport := n.(*Bitbucket).Client.HttpClient.Transport.(*http.Transport)
			defer transport.CloseIdleConnections()
			req, err := http.NewRequest(http.MethodGet, "https://api.bitbucket.org/2.0/repositories/foo/bar", nil)
			g.Expect(err).ToNot(HaveOccurred())
			gotProxy, err := transport.Proxy(req)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(gotProxy).To(Equal(proxyURL))
			if withTLS {
				g.Expect(transport.TLSClientConfig).ToNot(BeIdenticalTo(tlsConfig))
				g.Expect(transport.TLSClientConfig).To(Equal(tlsConfig))
			}
		})
	}
}

func TestBitbucketTLS(t *testing.T) {
	g := NewWithT(t)
	requests := make(chan string, 2)
	authHeaders := make(chan string, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method
		authHeaders <- r.Header.Get("Authorization")
		g.Expect(r.TLS).ToNot(BeNil())
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
		}
		_, err := io.WriteString(w, "{}")
		g.Expect(err).ToNot(HaveOccurred())
	}))
	defer server.Close()

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	n, err := New(t.Context(), apiv1.BitbucketProvider,
		WithURL("https://bitbucket.org/foo/bar"),
		WithToken("test-token"),
		WithCommitStatus("test-status"),
		WithTLSConfig(&tls.Config{RootCAs: pool}),
	)
	g.Expect(err).ToNot(HaveOccurred())
	b := n.(*Bitbucket)
	b.Client.SetApiBaseURL(*parseProxyURL(t, server.URL+"/2.0"))
	defer b.Client.HttpClient.CloseIdleConnections()

	event := testEvent()
	event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:69b59063470310ebbd88a9156325322a124e55a3"
	g.Expect(b.Post(t.Context(), event)).To(Succeed())
	g.Expect(requests).To(Receive(Equal(http.MethodGet)))
	g.Expect(authHeaders).To(Receive(Equal("Bearer test-token")))
	g.Expect(requests).To(Receive(Equal(http.MethodPost)))
	g.Expect(authHeaders).To(Receive(Equal("Bearer test-token")))
}

func TestNewBitbucket(t *testing.T) {
	g := NewWithT(t)
	n, err := NewBitbucket(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://bitbucket.org/foo/bar",
		Token:        "test-token",
	})
	g.Expect(err).ToNot(HaveOccurred())
	b := n.(*Bitbucket)
	g.Expect(b.Owner).To(Equal("foo"))
	g.Expect(b.Repo).To(Equal("bar"))
	g.Expect(b.CommitStatus).To(Equal("kustomization/gitops-system/0c9c2e41"))
}

func TestNewBitbucketEmptyCommitStatus(t *testing.T) {
	g := NewWithT(t)
	_, err := NewBitbucket(t.Context(), &notifierOptions{URL: "https://bitbucket.org/foo/bar", Token: "test-token"})
	g.Expect(err).To(HaveOccurred())
}

func TestNewBitbucketInvalidUrl(t *testing.T) {
	g := NewWithT(t)
	_, err := NewBitbucket(t.Context(), &notifierOptions{CommitStatus: "kustomization/gitops-system/0c9c2e41", URL: "https://bitbucket.org/foo/bar/baz", Token: "test-token"})
	g.Expect(err).To(HaveOccurred())
}

func TestNewBitbucketEmptyToken(t *testing.T) {
	g := NewWithT(t)
	_, err := NewBitbucket(t.Context(), &notifierOptions{CommitStatus: "kustomization/gitops-system/0c9c2e41", URL: "https://bitbucket.org/foo/bar"})
	g.Expect(err).To(HaveOccurred())
}

func TestBitbucket_Post_UsesCommitStatusAsName(t *testing.T) {
	g := NewWithT(t)

	commitStatus := "custom/status/from-expr"
	const targetURL = "https://example.com/app"
	var gotName, gotKey, gotURL string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/statuses/build/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Not found"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/statuses/build"):
			body, err := io.ReadAll(r.Body)
			g.Expect(err).ToNot(HaveOccurred())
			var payload map[string]any
			g.Expect(json.Unmarshal(body, &payload)).To(Succeed())
			gotName, _ = payload["name"].(string)
			gotKey, _ = payload["key"].(string)
			gotURL, _ = payload["url"].(string)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	n, err := NewBitbucket(t.Context(), &notifierOptions{CommitStatus: commitStatus, CommitStatusTargetURL: targetURL, URL: "https://bitbucket.org/foo/bar", Token: "test-token"})
	g.Expect(err).ToNot(HaveOccurred())
	b := n.(*Bitbucket)

	apiURL, err := url.Parse(ts.URL + "/2.0")
	g.Expect(err).ToNot(HaveOccurred())
	b.Client.SetApiBaseURL(*apiURL)
	b.Client.HttpClient = ts.Client()

	event := eventv1.Event{
		Severity: eventv1.EventSeverityInfo,
		InvolvedObject: corev1.ObjectReference{
			Kind: "Kustomization",
			Name: "gitops-system",
		},
		Metadata: map[string]string{
			eventv1.MetaRevisionKey: "main@sha1:69b59063470310ebbd88a9156325322a124e55a3",
		},
		Reason: "ApplySucceeded",
	}

	err = b.Post(context.Background(), event)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(gotName).To(Equal(commitStatus))
	g.Expect(gotKey).To(Equal(sha1String(commitStatus)))
	g.Expect(gotURL).To(Equal(targetURL))

	// Regression guard: Name must not fall back to formatNameAndDescription.
	formattedName, _ := formatNameAndDescription(event)
	g.Expect(gotName).ToNot(Equal(formattedName))
}
