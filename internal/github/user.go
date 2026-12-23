package github

import (
	"context"
	"errors"
	"net/http"
)

// User returns the immutable id and the login of the GitHub user a user
// access token belongs to.
func (c *Client) User(ctx context.Context, token string) (id int64, login string, err error) {
	if token == "" {
		return 0, "", errors.New("github: empty user token")
	}
	rep, err := c.send(ctx, http.MethodGet, c.BaseURL+"/user", token, nil, "")
	if err != nil {
		return 0, "", err
	}
	var out struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := decode(rep, &out); err != nil {
		return 0, "", err
	}
	if out.ID <= 0 || out.Login == "" {
		return 0, "", errors.New("github: user response without id or login")
	}
	return out.ID, out.Login, nil
}
