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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	eventv1 "github.com/fluxcd/pkg/apis/event/v1"

	. "github.com/onsi/gomega"
)

func TestNewGitLabBasic(t *testing.T) {
	gomega := NewWithT(t)
	n, err := NewGitLab(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://gitlab.com/foo/bar",
		Token:        "foobar",
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitlab := n.(*GitLab)
	gomega.Expect(gitlab.Id).To(Equal("foo/bar"))
	gomega.Expect(gitlab.CommitStatus).To(Equal("kustomization/gitops-system/0c9c2e41"))
}

func TestNewGitLabSubgroups(t *testing.T) {
	gomega := NewWithT(t)
	n, err := NewGitLab(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://gitlab.com/foo/bar/baz",
		Token:        "foobar",
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gomega.Expect(n.(*GitLab).Id).To(Equal("foo/bar/baz"))
}

func TestNewGitLabSelfHosted(t *testing.T) {
	gomega := NewWithT(t)
	n, err := NewGitLab(t.Context(), &notifierOptions{
		CommitStatus: "kustomization/gitops-system/0c9c2e41",
		URL:          "https://example.com/foo/bar",
		Token:        "foo:bar",
	})
	gomega.Expect(err).ToNot(HaveOccurred())
	gitlab := n.(*GitLab)
	gomega.Expect(gitlab.Id).To(Equal("foo/bar"))
	gomega.Expect(gitlab.Client.BaseURL().Host).To(Equal("example.com"))
}

func TestNewGitLabEmptyToken(t *testing.T) {
	g := NewWithT(t)
	_, err := NewGitLab(t.Context(), &notifierOptions{CommitStatus: "kustomization/gitops-system/0c9c2e41", URL: "https://gitlab.com/foo/bar"})
	g.Expect(err).To(HaveOccurred())
}

func TestNewGitLabEmptyCommitStatus(t *testing.T) {
	g := NewWithT(t)
	_, err := NewGitLab(t.Context(), &notifierOptions{URL: "https://gitlab.com/foo/bar", Token: "foobar"})
	g.Expect(err).To(HaveOccurred())
}

func TestGitLabCommitStatusTargetURL(t *testing.T) {
	const sha = "69b59063470310ebbd88a9156325322a124e55a3"
	const targetURL = "https://example.com/app"
	event := testEvent()
	event.Metadata[eventv1.MetaRevisionKey] = "main@sha1:" + sha
	_, desc := formatNameAndDescription(event)
	for _, tt := range []struct {
		name, existingURL, targetURL string
		posts                        int32
	}{
		{name: "unchanged", existingURL: targetURL, targetURL: targetURL},
		{name: "changed link", existingURL: "https://example.com/old", targetURL: targetURL, posts: 1},
		{name: "no override", existingURL: targetURL},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					g.Expect(json.NewEncoder(w).Encode([]map[string]string{{
						"name": "test-status", "sha": sha, "status": "success",
						"description": desc, "target_url": tt.existingURL,
					}})).To(Succeed())
					return
				}
				var payload map[string]any
				g.Expect(json.NewDecoder(r.Body).Decode(&payload)).To(Succeed())
				g.Expect(payload["target_url"]).To(Equal(tt.targetURL))
				posts.Add(1)
				g.Expect(json.NewEncoder(w).Encode(payload)).To(Succeed())
			}))
			defer server.Close()
			n, err := NewGitLab(t.Context(), &notifierOptions{
				CommitStatus: "test-status", CommitStatusTargetURL: tt.targetURL,
				URL: server.URL + "/foo/bar", Token: "test-token",
			})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(n.Post(t.Context(), event)).To(Succeed())
			g.Expect(posts.Load()).To(Equal(tt.posts))
		})
	}
}
