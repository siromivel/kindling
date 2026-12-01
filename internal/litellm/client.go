// Package litellm drives a LiteLLM proxy through its management API.
package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Client is a minimal client for LiteLLM's management API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// MasterKey is the proxy's admin key.
	MasterKey string
}

// APIError is an error response from LiteLLM.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("litellm: %s (HTTP %d)", e.Message, e.Status)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	if c.MasterKey == "" {
		return errors.New("LITELLM_MASTER_KEY isn't set; kindling needs it, in the environment or .env, to manage LiteLLM")
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.MasterKey)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &APIError{Status: resp.StatusCode, Message: errorMessage(data)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// errorMessage reads LiteLLM's usual {"error": {"message": ...}}, falling back
// to the whole body.
func errorMessage(data []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return string(bytes.TrimSpace(data))
}

// Credential is a named set of provider credentials. LiteLLM masks values
// whose names look sensitive (api_key) when it returns them.
type Credential struct {
	Name   string         `json:"credential_name"`
	Values map[string]any `json:"credential_values"`
	Info   map[string]any `json:"credential_info"`
}

// Deployment is one model behind a public model name. Deployments that share
// a Name form a group: LiteLLM picks among those with the lowest Order by
// Weight, and moves on to the next Order when they fail.
type Deployment struct {
	Name   string `json:"model_name"`
	Params Params `json:"litellm_params"`
	Info   Info   `json:"model_info"`
}

type Params struct {
	// Model is "<provider>/<upstream model>".
	Model      string  `json:"model"`
	Credential string  `json:"litellm_credential_name"`
	Weight     float64 `json:"weight"`
	Order      float64 `json:"order"`
	// NoLog leaves successful requests out of the spend logs.
	NoLog bool `json:"no-log"`
}

type Info struct {
	ID        string `json:"id,omitempty"`
	ManagedBy string `json:"managed_by,omitempty"`
	// Model is the kindling model this deployment serves.
	Model string `json:"kindling_model,omitempty"`
}

func (c *Client) ListCredentials(ctx context.Context) ([]Credential, error) {
	var out struct{ Credentials []Credential }
	return out.Credentials, c.do(ctx, http.MethodGet, "/credentials", nil, &out)
}

func (c *Client) CreateCredential(ctx context.Context, cred Credential) error {
	return c.do(ctx, http.MethodPost, "/credentials", cred, nil)
}

// UpdateCredential merges cred's values and info into the stored ones.
func (c *Client) UpdateCredential(ctx context.Context, cred Credential) error {
	return c.do(ctx, http.MethodPatch, "/credentials/"+url.PathEscape(cred.Name), cred, nil)
}

func (c *Client) DeleteCredential(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/credentials/"+url.PathEscape(name), nil, nil)
}

// ListDeployments returns every deployment, including ones kindling doesn't
// manage. Their params can hold anything, so only the credential is read.
//
// It uses /v2/model/info because /model/info is an error when there are none.
func (c *Client) ListDeployments(ctx context.Context) ([]Deployment, error) {
	var all []Deployment
	for page := 1; ; page++ {
		var out struct {
			Data []struct {
				Name   string          `json:"model_name"`
				Params json.RawMessage `json:"litellm_params"`
				Info   json.RawMessage `json:"model_info"`
			}
			TotalPages int `json:"total_pages"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/v2/model/info?page=%d&size=500", page), nil, &out); err != nil {
			return nil, err
		}
		for _, x := range out.Data {
			d := Deployment{Name: x.Name}
			if err := json.Unmarshal(x.Info, &d.Info); err != nil || d.Info.ManagedBy != owner {
				var p struct {
					Credential string `json:"litellm_credential_name"`
				}
				json.Unmarshal(x.Params, &p)
				d.Info, d.Params.Credential = Info{}, p.Credential
			} else if err := json.Unmarshal(x.Params, &d.Params); err != nil {
				return nil, fmt.Errorf("deployment %s of %q: %w", d.Info.ID, d.Name, err)
			}
			all = append(all, d)
		}
		if page >= out.TotalPages {
			return all, nil
		}
	}
}

func (c *Client) CreateDeployment(ctx context.Context, d Deployment) error {
	return c.do(ctx, http.MethodPost, "/model/new", d, nil)
}

// UpdateDeployment replaces the params kindling sets. Others are kept.
func (c *Client) UpdateDeployment(ctx context.Context, id string, p Params) error {
	return c.do(ctx, http.MethodPatch, "/model/"+url.PathEscape(id)+"/update", map[string]any{"litellm_params": p}, nil)
}

func (c *Client) DeleteDeployment(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/model/delete", map[string]string{"id": id}, nil)
}
