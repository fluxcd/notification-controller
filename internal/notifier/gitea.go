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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"gitea.dev/sdk"
	eventv1 "github.com/fluxcd/pkg/apis/event/v1"
	"github.com/fluxcd/pkg/apis/meta"
	ctrl "sigs.k8s.io/controller-runtime"
)

type Gitea struct {
	Owner        string
	Repo         string
	CommitStatus string
	TargetURL    string
	Client       *gitea.Client
	Debug        bool

	host       string
	token      string
	httpClient *http.Client
}

var _ Interface = &Gitea{}

func NewGitea(ctx context.Context, opts *notifierOptions) (Interface, error) {
	if opts.CommitStatus == "" {
		return nil, errors.New("commit status cannot be empty")
	}

	clientInfo, err := NewGiteaClient(ctx, opts, false)
	if err != nil {
		return nil, err
	}

	return &Gitea{
		Owner:        clientInfo.Owner,
		Repo:         clientInfo.Repo,
		CommitStatus: opts.CommitStatus,
		TargetURL:    opts.CommitStatusTargetURL,
		Client:       clientInfo.Client,
		Debug:        os.Getenv("NOTIFIER_GITEA_DEBUG") == "true",
		host:         clientInfo.host,
		token:        clientInfo.token,
		httpClient:   clientInfo.httpClient,
	}, nil
}

func (g *Gitea) Post(ctx context.Context, event eventv1.Event) error {
	revString, ok := event.GetRevision()
	if !ok {
		return errors.New("missing revision metadata")
	}
	rev, err := parseRevision(revString)
	if err != nil {
		return err
	}
	state, err := toGiteaState(event)
	if err != nil {
		return err
	}

	_, desc := formatNameAndDescription(event)
	id := g.CommitStatus

	status := gitea.CreateStatusOption{
		State:       state,
		TargetURL:   g.TargetURL,
		Description: desc,
		Context:     id,
	}

	latest, err := g.latestStatus(ctx, rev, id)
	if err != nil {
		return fmt.Errorf("could not list commit statuses: %w", err)
	}
	if latest != nil && duplicateGiteaStatus([]*gitea.Status{latest}, &status) {
		if g.Debug {
			ctrl.Log.Info("gitea skip posting duplicate status",
				"owner", g.Owner, "repo", g.Repo, "commit_hash", rev, "context", status.Context)
		}
		return nil
	}

	if g.Debug {
		ctrl.Log.Info("gitea create commit begin",
			"owner", g.Owner, "repo", g.Repo, "event", event, "context", status.Context)
	}

	_, _, err = g.Client.CreateStatus(ctx, g.Owner, g.Repo, rev, status)
	if err != nil {
		if g.Debug {
			ctrl.Log.Error(err, "gitea create commit failed", "context", status.Context)
		}
		return err
	}

	if g.Debug {
		ctrl.Log.Info("gitea create commit ok", "context", status.Context)
	}

	return nil
}

const (
	// giteaCombinedStatusPageSize is the page size requested from the
	// combined status. Gitea caps it at MAX_RESPONSE_ITEMS, 50 by default.
	giteaCombinedStatusPageSize = 50
	// giteaCombinedStatusMaxPages bounds the pages read for one event.
	// A context that is not found is posted, as before.
	giteaCombinedStatusMaxPages = 20
)

// latestStatus returns the latest status of context name on rev, or nil
// if it has none. It reads the combined status, which holds one status
// per context. The list of all statuses is ordered by creation time, so
// the latest status of a context can be pages behind the statuses that
// other contexts posted on the same commit.
func (g *Gitea) latestStatus(ctx context.Context, rev, name string) (*gitea.Status, error) {
	for page := 1; page <= giteaCombinedStatusMaxPages; page++ {
		statuses, err := g.combinedStatusPage(ctx, rev, page)
		if err != nil {
			return nil, err
		}
		// A short page is not the last one when the server caps the
		// page size below the one requested, so read until a page is empty.
		if len(statuses) == 0 {
			break
		}
		for _, s := range statuses {
			if s.Context == name {
				return s, nil
			}
		}
	}
	return nil, nil
}

// combinedStatusPage reads one page of the combined status of rev.
// The SDK's GetCombinedStatus takes no page options, so it can only
// read the first page.
func (g *Gitea) combinedStatusPage(ctx context.Context, rev string, page int) ([]*gitea.Status, error) {
	u, err := url.Parse(g.host)
	if err != nil {
		return nil, err
	}
	u = u.JoinPath("api", "v1", "repos", g.Owner, g.Repo, "commits", rev, "status")
	u.RawQuery = url.Values{
		"page":  {strconv.Itoa(page)},
		"limit": {strconv.Itoa(giteaCombinedStatusPageSize)},
	}.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "token "+g.token)

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}

	var combined gitea.CombinedStatus
	err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBodyBytes)).Decode(&combined)
	// Gitea returns an empty body for a commit without statuses.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("could not decode combined status: %w", err)
	}
	return combined.Statuses, nil
}

func toGiteaState(event eventv1.Event) (gitea.StatusState, error) {
	// progressing events
	if event.HasReason(meta.ProgressingReason) {
		// pending
		return gitea.StatusPending, nil
	}
	switch event.Severity {
	case eventv1.EventSeverityInfo:
		return gitea.StatusSuccess, nil
	case eventv1.EventSeverityError:
		return gitea.StatusFailure, nil
	default:
		return gitea.StatusError, errors.New("can't convert to gitea state")
	}
}

// duplicateGiteaStatus return true if the latest status
// with a matching context has the same state and description
func duplicateGiteaStatus(statuses []*gitea.Status, status *gitea.CreateStatusOption) bool {
	if status == nil || statuses == nil {
		return false
	}

	for _, s := range statuses {
		if s.Context == "" || s.State == "" || s.Description == "" {
			continue
		}

		if s.Context == status.Context {
			if s.State == status.State && s.Description == status.Description &&
				(status.TargetURL == "" || s.TargetURL == status.TargetURL) {
				return true
			}

			return false
		}
	}

	return false
}
