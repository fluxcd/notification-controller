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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elazarl/goproxy"
	"golang.org/x/oauth2"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
	"github.com/fluxcd/pkg/auth/githubapp"
	"github.com/fluxcd/pkg/ssh"

	"github.com/google/go-github/v90/github"
	. "github.com/onsi/gomega"
)

func TestGitHubWrappedErrors(t *testing.T) {
	postStatus := func(ctx context.Context, address string) error {
		n, err := NewGitHub(ctx, &notifierOptions{CommitStatus: "test-status", URL: address, Token: "test-token"})
		if err != nil {
			return err
		}
		event := testEvent()
		event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:69b59063470310ebbd88a9156325322a124e55a3"
		return n.Post(ctx, event)
	}
	for _, tt := range []struct {
		name   string
		method string
		call   func(context.Context, string) error
		prefix string
	}{
		{
			name:   "authenticated user",
			method: http.MethodGet,
			call: func(ctx context.Context, address string) error {
				_, err := NewGitHubClient(ctx, &notifierOptions{URL: address, Token: "test-token"}, true)
				return err
			},
			prefix: "failed to get authenticated user info:",
		},
		{
			name:   "list statuses",
			method: http.MethodGet,
			call:   postStatus,
			prefix: "could not list commit statuses:",
		},
		{
			name:   "create status",
			method: http.MethodPost,
			call:   postStatus,
			prefix: "could not create commit status:",
		},
		{
			name:   "repository dispatch",
			method: http.MethodPost,
			call: func(ctx context.Context, address string) error {
				n, err := NewGitHubDispatch(ctx, &notifierOptions{URL: address, Token: "test-token"})
				if err != nil {
					return err
				}
				return n.Post(ctx, testEvent())
			},
			prefix: "could not send github repository dispatch webhook:",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := "[]"
				if strings.HasSuffix(r.URL.Path, "/status") {
					body = "{}"
				}
				if r.Method == tt.method {
					w.WriteHeader(http.StatusUnauthorized)
					body = `{"message":"invalid credentials"}`
				}
				_, err := io.WriteString(w, body)
				g.Expect(err).ToNot(HaveOccurred())
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := tt.call(ctx, server.URL+"/foo/bar")
			g.Expect(err).To(HaveOccurred())
			g.Expect(strings.HasPrefix(err.Error(), tt.prefix)).To(BeTrue())
			var responseErr *github.ErrorResponse
			g.Expect(errors.As(err, &responseErr)).To(BeTrue())
			g.Expect(responseErr.Response.StatusCode).To(Equal(http.StatusUnauthorized))
		})
	}
}

func TestCreateGitHubClientProxyAndTLS(t *testing.T) {
	for _, host := range []string{"github.com", "github.enterprise.invalid"} {
		t.Run(host, func(t *testing.T) {
			g := NewWithT(t)
			apiHost := host
			if host == "github.com" {
				apiHost = "api.github.com"
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				g.Expect(r.Host).To(Equal(apiHost))
				g.Expect(r.TLS).ToNot(BeNil())
				g.Expect(r.Header.Get("Authorization")).To(Equal("Bearer test-token"))
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, `{"login":"flux"}`)
				g.Expect(err).ToNot(HaveOccurred())
			}))
			defer server.Close()

			var connects atomic.Int32
			proxyHandler := goproxy.NewProxyHttpServer()
			proxyHandler.ConnectDial = func(network, addr string) (net.Conn, error) {
				g.Expect(addr).To(Equal(apiHost + ":443"))
				connects.Add(1)
				return net.DialTimeout(network, server.Listener.Addr().String(), time.Second)
			}
			proxy := httptest.NewServer(proxyHandler)
			defer proxy.Close()
			proxyURL := parseProxyURL(t, proxy.URL)

			pool := x509.NewCertPool()
			pool.AddCert(server.Certificate())
			tlsConfig := &tls.Config{RootCAs: pool, ServerName: "example.com"}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := createGitHubClient(ctx, "https://"+host, "test-token", proxyURL, tlsConfig)
			g.Expect(err).ToNot(HaveOccurred())
			transport := client.Client().Transport.(*oauth2.Transport).Base.(*http.Transport)
			defer transport.CloseIdleConnections()
			req, err := http.NewRequest(http.MethodGet, client.BaseURL(), nil)
			g.Expect(err).ToNot(HaveOccurred())
			gotProxy, err := transport.Proxy(req)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(gotProxy).To(Equal(proxyURL))
			g.Expect(transport.TLSClientConfig).ToNot(BeIdenticalTo(tlsConfig))
			g.Expect(transport.TLSClientConfig).To(Equal(tlsConfig))

			user, _, err := client.Users.Get(ctx, "")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(user.GetLogin()).To(Equal("flux"))
			g.Expect(connects.Load()).To(BeNumerically(">", 0))
		})
	}
}

func TestNewGitHubBasic(t *testing.T) {
	gm := NewWithT(t)
	n, err := NewGitHub(context.Background(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://github.com/foo/bar",
		Token:        "foobar",
	})
	gm.Expect(err).ToNot(HaveOccurred())
	g := n.(*GitHub)
	gm.Expect(g.Owner).To(Equal("foo"))
	gm.Expect(g.Repo).To(Equal("bar"))
	gm.Expect(g.Client.BaseURL()).To(HavePrefix("https://api.github.com/"))
	gm.Expect(g.CommitStatus).To(Equal("kustomization/gitops-system/0c9c2e41"))
}

func TestNewEmterpriseGitHubBasic(t *testing.T) {
	gm := NewWithT(t)
	n, err := NewGitHub(context.Background(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://foobar.com/foo/bar",
		Token:        "foobar",
	})
	gm.Expect(err).ToNot(HaveOccurred())
	g := n.(*GitHub)
	gm.Expect(g.Owner).To(Equal("foo"))
	gm.Expect(g.Repo).To(Equal("bar"))
	gm.Expect(g.Client.BaseURL()).To(HavePrefix("https://foobar.com/"))
	gm.Expect(g.CommitStatus).To(Equal("kustomization/gitops-system/0c9c2e41"))
}

func TestNewGitHubInvalidUrl(t *testing.T) {
	gm := NewWithT(t)
	_, err := NewGitHub(context.Background(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://github.com/foo/bar/baz",
		Token:        "foobar",
	})
	gm.Expect(err).To(HaveOccurred())
}

func TestNewGitHubEmptyToken(t *testing.T) {
	gm := NewWithT(t)
	_, err := NewGitHub(context.Background(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://github.com/foo/bar",
	})
	gm.Expect(err).To(HaveOccurred())
}

func TestNewGitHubEmptyCommitStatus(t *testing.T) {
	gm := NewWithT(t)
	_, err := NewGitHub(context.Background(), &notifierOptions{
		URL:   "https://github.com/foo/bar",
		Token: "foobar",
	})
	gm.Expect(err).To(HaveOccurred())
}

func TestNewGithubProvider(t *testing.T) {
	gm := NewWithT(t)
	appID := "123"
	installationID := "456"
	kp, _ := ssh.GenerateKeyPair(ssh.RSA_4096)
	expiresAt := time.Now().UTC().Add(time.Hour)

	for _, tt := range []struct {
		name       string
		secretData map[string][]byte
		wantErr    error
	}{
		{
			name:    "nil provider, no token",
			wantErr: errors.New("github token or github app details must be specified"),
		},
		{
			name:       "provider with no github options",
			secretData: map[string][]byte{},
			wantErr:    errors.New("github token or github app details must be specified"),
		},
		{
			name: "provider with missing app ID in options ",
			secretData: map[string][]byte{
				"githubAppInstallationID": []byte(installationID),
				"githubAppPrivateKey":     kp.PrivateKey,
			},
			wantErr: errors.New("github token or github app details must be specified"),
		},
		{
			name: "provider with missing app installation ID in options ",
			secretData: map[string][]byte{
				"githubAppID":         []byte(appID),
				"githubAppPrivateKey": kp.PrivateKey,
			},
			wantErr: errors.New("app installation owner or ID must be provided to use github app authentication"),
		},
		{
			name: "provider with missing app private key in options ",
			secretData: map[string][]byte{
				"githubAppID":             []byte(appID),
				"githubAppInstallationID": []byte(installationID),
			},
			wantErr: errors.New("private key must be provided to use github app authentication"),
		},
		{
			name: "provider with complete app authentication information",
			secretData: map[string][]byte{
				"githubAppID":             []byte(appID),
				"githubAppInstallationID": []byte(installationID),
				"githubAppPrivateKey":     kp.PrivateKey,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				var response []byte
				var err error
				response, err = json.Marshal(&githubapp.AppToken{Token: "access-token", ExpiresAt: expiresAt})
				gm.Expect(err).ToNot(HaveOccurred())
				w.Write(response)
			}
			srv := httptest.NewServer(http.HandlerFunc(handler))
			t.Cleanup(func() {
				srv.Close()
			})

			if len(tt.secretData) > 0 {
				tt.secretData["githubAppBaseURL"] = []byte(srv.URL)
			}
			_, err := NewGitHub(context.Background(), &notifierOptions{
				CommitStatus:      "0c9c2e41-d2f9-4f9b-9c41-bebc1984d67a",
				URL:               "https://github.com/foo/bar",
				ProviderName:      "foo",
				ProviderNamespace: "bar",
				SecretData:        tt.secretData,
			})
			if tt.wantErr != nil {
				gm.Expect(err).To(HaveOccurred())
				gm.Expect(err).To(Equal(tt.wantErr))
			} else {
				gm.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestGitHubPostDuplicateBehindOtherContexts(t *testing.T) {
	const sha = "69b59063470310ebbd88a9156325322a124e55a3"
	event := testEvent()
	event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:" + sha
	_, desc := formatNameAndDescription(event)

	others := func(n int) []*github.RepoStatus {
		var statuses []*github.RepoStatus
		for i := range n {
			statuses = append(statuses, ghStatus("success", fmt.Sprintf("kustomization/app-%d", i), "reconciliation succeeded"))
		}
		return statuses
	}

	for _, tt := range []struct {
		name      string
		targetURL string
		latest    *github.RepoStatus
		posts     int32
	}{
		{name: "unchanged", latest: ghStatus("success", "test-status", desc)},
		{name: "added target URL", targetURL: "https://example.com/app", posts: 1, latest: ghStatus("success", "test-status", desc)},
		{name: "changed state", latest: ghStatus("failure", "test-status", desc), posts: 1},
		{name: "changed description", latest: ghStatus("success", "test-status", "other"), posts: 1},
		{name: "no status yet", posts: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			// The combined status holds 150 other contexts, so the context's
			// latest status is on page 2. The status history starts with 50
			// newer statuses of other contexts.
			combined := others(150)
			if tt.latest != nil {
				combined = append(combined, tt.latest)
			}
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var body any
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/statuses/"+sha):
					var payload map[string]any
					g.Expect(json.NewDecoder(r.Body).Decode(&payload)).To(Succeed())
					if tt.targetURL != "" {
						g.Expect(payload["target_url"]).To(Equal(tt.targetURL))
					}
					posts.Add(1)
					body = tt.latest
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/"+sha+"/statuses"):
					body = others(50)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/commits/"+sha+"/status"):
					g.Expect(r.URL.Query().Get("per_page")).To(Equal("100"))
					page := combined[100:]
					if r.URL.Query().Get("page") != "2" {
						page = combined[:100]
						w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=100&page=2>; rel="next"`, r.Host, r.URL.Path))
					}
					body = &github.CombinedStatus{Statuses: page}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				g.Expect(json.NewEncoder(w).Encode(body)).To(Succeed())
			}))
			defer server.Close()

			n, err := NewGitHub(t.Context(), &notifierOptions{CommitStatus: "test-status", CommitStatusTargetURL: tt.targetURL, URL: server.URL + "/foo/bar", Token: "test-token"})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(n.Post(t.Context(), event)).To(Succeed())
			g.Expect(posts.Load()).To(Equal(tt.posts))
		})
	}
}

func TestDuplicateGithubStatus(t *testing.T) {
	gm := NewWithT(t)

	var tests = []struct {
		ss  []*github.RepoStatus
		s   *github.RepoStatus
		dup bool
	}{
		{[]*github.RepoStatus{ghStatus("success", "foo", "bar")}, ghStatus("success", "foo", "bar"), true},
		{[]*github.RepoStatus{ghStatus("success", "foo", "bar")}, ghStatus("failure", "foo", "bar"), false},
		{[]*github.RepoStatus{ghStatus("success", "foo", "bar")}, ghStatus("success", "baz", "bar"), false},
		{[]*github.RepoStatus{ghStatus("success", "foo", "bar")}, ghStatus("success", "foo", "baz"), false},
		{[]*github.RepoStatus{ghStatus("success", "baz", "bar"), ghStatus("success", "foo", "bar")}, ghStatus("success", "foo", "bar"), true},
	}

	for _, test := range tests {
		gm.Expect(duplicateGithubStatus(test.ss, test.s)).To(Equal(test.dup))
	}
}

func ghStatus(state string, context string, description string) *github.RepoStatus {
	return &github.RepoStatus{
		State:       &state,
		Context:     &context,
		Description: &description,
	}
}
