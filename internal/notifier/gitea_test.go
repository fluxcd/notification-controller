/*
Copyright 2022 The Flux authors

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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitea.dev/sdk"

	apiv1 "github.com/fluxcd/notification-controller/api/v1"
	testproxy "github.com/fluxcd/notification-controller/tests/proxy"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/gomega"
)

func TestGiteaProviderContext(t *testing.T) {
	for _, stage := range []string{"user", "list", "create"} {
		t.Run(stage, func(t *testing.T) {
			g := NewWithT(t)
			cancelled := make(chan struct{}, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				current := "list"
				body := "[]"
				switch {
				case r.URL.Path == "/api/v1/user":
					current, body = "user", `{"login":"flux"}`
				case strings.HasSuffix(r.URL.Path, "/status"):
					body = "{}"
				case r.Method == http.MethodPost:
					current, body = "create", "{}"
				}
				if current == stage {
					select {
					case <-r.Context().Done():
						cancelled <- struct{}{}
					case <-release:
					}
					return
				}
				if _, err := io.WriteString(w, body); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			defer close(release)
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				providerType := apiv1.GiteaProvider
				if stage == "user" {
					providerType = apiv1.GiteaPullRequestCommentProvider
				}
				n, err := New(ctx, providerType, WithURL(server.URL+"/foo/bar"), WithToken("token"),
					WithCommitStatus("status"), WithProviderUID("provider"))
				if err == nil && (stage == "list" || stage == "create") {
					event := testEvent()
					event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:69b59063470310ebbd88a9156325322a124e55a3"
					err = n.Post(ctx, event)
				}
				done <- err
			}()
			g.Eventually(done, "2s").Should(Receive(MatchError(ContainSubstring("context deadline exceeded"))))
			g.Eventually(cancelled, "2s").Should(Receive())
		})
	}
}

// newTestHTTPServer returns an HTTP server mimicking parts of Gitea's API so that tests don't
// need to rely on 3rd-party components to be available (like the try.gitea.io server).
func newTestHTTPServer(t *testing.T) *httptest.Server {
	return httptest.NewServer(newGiteaStubHandler(t))
}

// newTestHTTPSServer returns an HTTPS server mimicking parts of Gitea's API so that tests don't
// need to rely on 3rd-party components to be available (like the try.gitea.io server).
func newTestHTTPSServer(t *testing.T) *httptest.Server {
	return httptest.NewTLSServer(newGiteaStubHandler(t))
}

func newGiteaStubHandler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			fmt.Fprintf(w, `{"version":"1.18.3"}`)
		case "/api/v1/repos/foo/bar/commits/69b59063470310ebbd88a9156325322a124e55a3/status":
			fmt.Fprintf(w, "{}")
		case "/api/v1/repos/foo/bar/statuses/69b59063470310ebbd88a9156325322a124e55a3":
			fmt.Fprintf(w, "{}")
		case "/api/v1/repos/foo/bar/commits/8a9156325322a124e55a369b59063470310ebbd8/status":
			fmt.Fprintf(w, "{}")
		case "/api/v1/repos/foo/bar/statuses/8a9156325322a124e55a369b59063470310ebbd8":
			fmt.Fprintf(w, "{}")
		default:
			t.Logf("unknown %s request at %s", r.Method, r.URL.Path)
		}
	})
}

func TestNewGiteaBasic(t *testing.T) {
	gomega := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitea := n.(*Gitea)
	gomega.Expect(gitea.Owner).To(Equal("foo"))
	gomega.Expect(gitea.Repo).To(Equal("bar"))
}

func TestNewGiteaWithTLSConfig(t *testing.T) {
	gomega := NewWithT(t)
	srv := newTestHTTPSServer(t)
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())
	tlsConfig := &tls.Config{RootCAs: certPool}

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
		TLSConfig:    tlsConfig,
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitea := n.(*Gitea)
	gomega.Expect(gitea.Owner).To(Equal("foo"))
	gomega.Expect(gitea.Repo).To(Equal("bar"))
}

func TestNewGiteaNoCertificate(t *testing.T) {
	g := NewWithT(t)
	srv := newTestHTTPSServer(t)
	defer srv.Close()

	certPool := x509.NewCertPool()
	tlsConfig := &tls.Config{RootCAs: certPool}

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
		TLSConfig:    tlsConfig,
	})
	g.Expect(err).ToNot(HaveOccurred())

	event := testEvent()
	event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:69b59063470310ebbd88a9156325322a124e55a3"
	g.Expect(n.Post(t.Context(), event)).To(MatchError(ContainSubstring("tls: failed to verify certificate: x509: certificate signed by unknown authority")))
}

func TestNewGiteaWithProxyURL(t *testing.T) {
	gomega := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()
	proxyAddr, _ := testproxy.New(t)
	proxyURL := fmt.Sprintf("http://%s", proxyAddr)

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
		ProxyURL:     parseProxyURL(t, proxyURL),
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitea := n.(*Gitea)
	gomega.Expect(gitea.Owner).To(Equal("foo"))
	gomega.Expect(gitea.Repo).To(Equal("bar"))
}

func TestNewGiteaWithProxyURLAndTLSConfig(t *testing.T) {
	gomega := NewWithT(t)
	srv := newTestHTTPSServer(t)
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())
	tlsConfig := &tls.Config{RootCAs: certPool}

	proxyAddr, _ := testproxy.New(t)
	proxyURL := fmt.Sprintf("http://%s", proxyAddr)

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
		ProxyURL:     parseProxyURL(t, proxyURL),
		TLSConfig:    tlsConfig,
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitea := n.(*Gitea)
	gomega.Expect(gitea.Owner).To(Equal("foo"))
	gomega.Expect(gitea.Repo).To(Equal("bar"))
}

func TestNewGiteaInvalidUrl(t *testing.T) {
	g := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()

	_, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar/baz",
		Token:        "foobar",
	})
	g.Expect(err).To(MatchError(ContainSubstring("invalid repository id")))
}

func TestNewGiteaEmptyToken(t *testing.T) {
	g := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()

	_, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
	})
	g.Expect(err).To(MatchError(ContainSubstring("gitea token cannot be empty")))
}

func TestNewGiteaEmptyCommitStatus(t *testing.T) {
	g := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()

	_, err := NewGitea(t.Context(), &notifierOptions{
		URL:   srv.URL + "/foo/bar",
		Token: "foobar",
	})
	g.Expect(err).To(MatchError(ContainSubstring("commit status cannot be empty")))
}

func TestGitea_Post(t *testing.T) {
	gomega := NewWithT(t)
	srv := newTestHTTPServer(t)
	defer srv.Close()

	n, err := NewGitea(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          srv.URL + "/foo/bar",
		Token:        "foobar",
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitea := n.(*Gitea)

	for _, tt := range []struct {
		name  string
		event eventv1.Event
	}{
		{
			name: "revision key",
			event: eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind:      "Kustomization",
					Namespace: "flux-system",
					Name:      "podinfo-repo",
				},
				Severity: "info",
				Timestamp: metav1.Time{
					Time: time.Now(),
				},
				Metadata: map[string]string{
					eventv1.MetaRevisionKey: "main@sha1:69b59063470310ebbd88a9156325322a124e55a3",
				},
				Message: "Service/podinfo/podinfo configured",
				Reason:  "",
			},
		},
		{
			name: "origin revision key",
			event: eventv1.Event{
				InvolvedObject: corev1.ObjectReference{
					Kind:      "Kustomization",
					Namespace: "flux-system",
					Name:      "podinfo-repo",
				},
				Severity: "info",
				Timestamp: metav1.Time{
					Time: time.Now(),
				},
				Metadata: map[string]string{
					eventv1.MetaRevisionKey:       "main@sha1:69b59063470310ebbd88a9156325322a124e55a3",
					eventv1.MetaOriginRevisionKey: "main@sha1:8a9156325322a124e55a369b59063470310ebbd8",
				},
				Message: "Service/podinfo/podinfo configured",
				Reason:  "",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := gitea.Post(context.Background(), tt.event)
			g.Expect(err).ToNot(HaveOccurred())
		})
	}
}

func TestGiteaPostDuplicateBehindOtherContexts(t *testing.T) {
	const sha = "69b59063470310ebbd88a9156325322a124e55a3"
	event := testEvent()
	event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:" + sha
	_, desc := formatNameAndDescription(event)

	status := func(state gitea.StatusState, context, description string) *gitea.Status {
		return &gitea.Status{State: state, Context: context, Description: description}
	}
	others := func(n int) []*gitea.Status {
		var statuses []*gitea.Status
		for i := range n {
			statuses = append(statuses, status(gitea.StatusSuccess, fmt.Sprintf("kustomization/app-%d", i), "reconciliation succeeded"))
		}
		return statuses
	}

	for _, tt := range []struct {
		name      string
		targetURL string
		latest    *gitea.Status
		posts     int32
		maxPage   int
	}{
		{name: "unchanged", latest: status(gitea.StatusSuccess, "test-status", desc)},
		{name: "added target URL", targetURL: "https://example.com/app", posts: 1, latest: status(gitea.StatusSuccess, "test-status", desc)},
		{name: "changed state", latest: status(gitea.StatusFailure, "test-status", desc), posts: 1},
		{name: "changed description", latest: status(gitea.StatusSuccess, "test-status", "other"), posts: 1},
		{name: "no status yet", posts: 1},
		{name: "unchanged with page size capped by the server", latest: status(gitea.StatusSuccess, "test-status", desc), maxPage: 20},
		{name: "no status yet with page size capped by the server", posts: 1, maxPage: 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// The combined status holds 120 other contexts, so the context's
			// latest status is on page 3, or page 7 when the server caps the
			// page size at 20. The status history starts with 50 newer
			// statuses of other contexts.
			pageSize := 50
			if tt.maxPage > 0 {
				pageSize = tt.maxPage
			}
			combined := others(120)
			if tt.latest != nil {
				combined = append(combined, tt.latest)
			}
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body any
				switch {
				case r.URL.Path == "/api/v1/version":
					body = map[string]string{"version": "1.24.0"}
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/foo/bar/statuses/"+sha:
					var payload map[string]any
					g.Expect(json.NewDecoder(r.Body).Decode(&payload)).To(Succeed())
					if tt.targetURL != "" {
						g.Expect(payload["target_url"]).To(Equal(tt.targetURL))
					}
					posts.Add(1)
					body = map[string]any{}
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/foo/bar/commits/"+sha+"/statuses":
					body = others(50)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/foo/bar/commits/"+sha+"/status":
					g.Expect(r.Header.Get("Authorization")).To(Equal("token test-token"))
					g.Expect(r.URL.Query().Get("limit")).To(Equal("50"))
					page, err := strconv.Atoi(r.URL.Query().Get("page"))
					g.Expect(err).ToNot(HaveOccurred())
					start := min((page-1)*pageSize, len(combined))
					body = &gitea.CombinedStatus{Statuses: combined[start:min(start+pageSize, len(combined))]}
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				g.Expect(json.NewEncoder(w).Encode(body)).To(Succeed())
			}))
			defer server.Close()

			n, err := NewGitea(t.Context(), &notifierOptions{CommitStatus: "test-status", CommitStatusTargetURL: tt.targetURL, URL: server.URL + "/foo/bar", Token: "test-token"})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(n.Post(t.Context(), event)).To(Succeed())
			g.Expect(posts.Load()).To(Equal(tt.posts))
		})
	}
}
