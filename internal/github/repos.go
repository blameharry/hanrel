package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// RepoInfo is a repo an installation covers, for the repo picker.
type RepoInfo struct {
	Repo
	Private bool
}

// InstallationRepos lists every repo an installation covers, with a token
// that can read metadata only. The token is not cached: it spans the
// installation, unlike every other one, which names a single repo.
func (c *Client) InstallationRepos(ctx context.Context, inst int64) ([]RepoInfo, error) {
	tok, err := c.mint(ctx, inst, scope{Permissions: permMeta})
	if err != nil {
		return nil, err
	}
	fetch := func(u, _ string) (reply, error) { return c.send(ctx, http.MethodGet, u, tok.Value, nil, "") }
	pages, _, _, _, err := c.walk(fetch, "/installation/repositories?per_page=100", "")
	if err != nil {
		return nil, err
	}
	var out []RepoInfo
	for _, p := range pages {
		var raw struct {
			Repositories []struct {
				ID            int64  `json:"id"`
				Name          string `json:"name"`
				Private       bool   `json:"private"`
				DefaultBranch string `json:"default_branch"`
				Owner         struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repositories"`
		}
		if err := json.Unmarshal(p, &raw); err != nil {
			return nil, errors.New("github: bad installation repositories response")
		}
		for _, r := range raw.Repositories {
			out = append(out, RepoInfo{Repo{ID: r.ID, Owner: r.Owner.Login, Name: r.Name, DefaultBranch: r.DefaultBranch, Installation: inst}, r.Private})
		}
	}
	return out, nil
}
