package github

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Pull is a pull request of a run.
type Pull struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	// State is open or closed. Merged is closed too.
	State string `json:"state"`
	Head  struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// Pull returns the pull request of a branch to the default one, open or closed, or false if there is none.
func (a *App) Pull(ctx context.Context, t Token, branch string) (Pull, bool, error) {
	owner, _, _ := strings.Cut(t.Repo.Name, "/")
	query := url.Values{"state": {"all"}, "head": {owner + ":" + branch}, "base": {t.Repo.DefaultBranch}, "per_page": {"1"}}
	var found []Pull
	if err := a.call(ctx, http.MethodGet, "/repos/"+t.Repo.Name+"/pulls?"+query.Encode(), t.Value(), nil, &found); err != nil {
		return Pull{}, false, err
	}
	if len(found) == 0 {
		return Pull{}, false, nil
	}
	return found[0], true, nil
}

// OpenPull asks to merge a branch into the default one, or returns the pull request it already
// has: a restart may have come between opening it and writing it down.
func (a *App) OpenPull(ctx context.Context, t Token, branch, title, body string) (Pull, error) {
	if pull, ok, err := a.Pull(ctx, t, branch); ok || err != nil {
		return pull, err
	}
	var pull Pull
	err := a.call(ctx, http.MethodPost, "/repos/"+t.Repo.Name+"/pulls", t.Value(), map[string]any{
		"title": title, "body": body, "head": branch, "base": t.Repo.DefaultBranch, "maintainer_can_modify": false,
	}, &pull)
	if err == nil && (pull.Number == 0 || pull.URL == "") {
		err = errors.New("GitHub's answer has no pull request")
	}
	return pull, err
}
