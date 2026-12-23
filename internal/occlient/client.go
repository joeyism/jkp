// Package occlient contains the OpenCode HTTP API compatibility layer.
package occlient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// APIVersion identifies the OpenCode server API contract.
type APIVersion uint8

const (
	APIV1 APIVersion = 1
	APIV2 APIVersion = 2
)

// Session is the compatibility representation of an OpenCode session record.
type Session struct {
	ID        string
	ParentID  string
	Directory string
	Updated   int64
	Archived  bool
}

// Client performs version-specific OpenCode API requests against one server.
type Client struct {
	BaseURL     string
	Username    string
	Password    string
	Version     APIVersion
	HTTP        *http.Client
	ServiceFile string
	SessionID   string
	Directory   string
}

func (c *Client) httpClient() *http.Client {
	return SafeHTTPClient(c.HTTP)
}

// SafeHTTPClient clones the transport configuration but refuses redirects.
// Even same-host redirects can target an unrelated application or API route.
func SafeHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy
}

func (c *Client) username() string {
	if c.Username == "" {
		return "opencode"
	}
	return c.Username
}

func (v APIVersion) String() string {
	switch v {
	case APIV1:
		return "v1"
	case APIV2:
		return "v2"
	default:
		return "unknown"
	}
}

// Probe positively identifies an OpenCode server. It will not interpret a
// generic HTML fallback, an authentication failure, or a broken API response
// as evidence of either version.
func Probe(baseURL, username, password string, client *http.Client) (APIVersion, error) {
	return ProbeContext(context.Background(), baseURL, username, password, client)
}

// ProbeContext identifies a connection using only cancellable read requests.
func ProbeContext(ctx context.Context, baseURL, username, password string, client *http.Client) (APIVersion, error) {
	client = SafeHTTPClient(client)
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return 0, fmt.Errorf("OpenCode URL is empty")
	}
	status, body, err := get(ctx, client, baseURL+"/api/info", username, password)
	if err != nil {
		return 0, err
	}
	switch status {
	case http.StatusOK:
		var info struct {
			Version string          `json:"version"`
			PID     int             `json:"pid"`
			URLs    json.RawMessage `json:"urls"`
		}
		if err := json.Unmarshal(body, &info); err != nil || strings.TrimSpace(info.Version) == "" {
			return 0, fmt.Errorf("OpenCode /api/info did not return a valid V2 server identity")
		}
		var urls []string
		validURLs := json.Unmarshal(info.URLs, &urls) == nil && urls != nil
		if info.PID <= 0 && !validURLs {
			return 0, fmt.Errorf("OpenCode /api/info did not return a valid V2 server identity")
		}
		return APIV2, nil
	case http.StatusNotFound:
		// V1's health endpoint is positive identification. Do not treat an
		// SPA catch-all that returns 200 HTML for /api/info as V2.
	default:
		return 0, fmt.Errorf("OpenCode API probe /api/info: HTTP %d", status)
	}

	status, body, err = get(ctx, client, baseURL+"/global/health", username, password)
	if err != nil {
		return 0, err
	}
	if status == http.StatusNotFound {
		// Some V1 releases predate /global/health. /path is V1-specific
		// and must decode as a directory response to count as identification.
		status, body, err = get(ctx, client, baseURL+"/path", username, password)
		if err != nil {
			return 0, err
		}
		if status != http.StatusOK {
			return 0, fmt.Errorf("OpenCode API probe /path: HTTP %d", status)
		}
		var path struct {
			Directory string `json:"directory"`
			Worktree  string `json:"worktree"`
		}
		if err := json.Unmarshal(body, &path); err != nil || path.Directory == "" && path.Worktree == "" {
			return 0, fmt.Errorf("OpenCode /path did not return a V1 directory response")
		}
		return APIV1, nil
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("OpenCode API probe /global/health: HTTP %d", status)
	}
	var health struct {
		Healthy bool `json:"healthy"`
	}
	if err := json.Unmarshal(body, &health); err != nil || !health.Healthy {
		return 0, fmt.Errorf("OpenCode /global/health did not return a healthy V1 server")
	}
	return APIV1, nil
}

// ListSessions returns all top-level, unarchived sessions from the requested
// directory. V2's cursor is opaque and is followed until exhausted.
func (c *Client) ListSessions(ctx context.Context, directory string) ([]Session, error) {
	if c.Version != APIV1 && c.Version != APIV2 {
		return nil, fmt.Errorf("OpenCode API version is not set")
	}
	if c.Version == APIV1 {
		var sessions []struct {
			ID        string `json:"id"`
			ParentID  string `json:"parentID"`
			Directory string `json:"directory"`
			Time      struct {
				Updated  int64 `json:"updated"`
				Archived int64 `json:"archived"`
			} `json:"time"`
		}
		endpoint := c.endpoint("/session")
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		if directory != "" {
			query := u.Query()
			query.Set("directory", directory)
			u.RawQuery = query.Encode()
		}
		if err := c.getJSON(ctx, u.String(), &sessions); err != nil {
			return nil, err
		}
		out := make([]Session, 0, len(sessions))
		for _, session := range sessions {
			out = append(out, Session{
				ID: session.ID, ParentID: session.ParentID,
				Directory: session.Directory, Updated: session.Time.Updated, Archived: session.Time.Archived > 0,
			})
		}
		return out, nil
	}

	var out []Session
	cursor := ""
	seen := make(map[string]struct{})
	for {
		u, err := url.Parse(c.endpoint("/api/session"))
		if err != nil {
			return nil, err
		}
		query := u.Query()
		if cursor != "" {
			query.Set("cursor", cursor)
		} else {
			query.Set("parentID", "null")
			query.Set("archived", "false")
			query.Set("order", "desc")
			if directory != "" {
				query.Set("directory", directory)
			}
		}
		u.RawQuery = query.Encode()

		var page struct {
			Data []struct {
				ID       string `json:"id"`
				ParentID string `json:"parentID"`
				Time     struct {
					Updated  int64 `json:"updated"`
					Archived int64 `json:"archived"`
				} `json:"time"`
				Location struct {
					Directory string `json:"directory"`
				} `json:"location"`
			} `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if err := c.getJSON(ctx, u.String(), &page); err != nil {
			return nil, err
		}
		for _, session := range page.Data {
			if session.ParentID != "" || session.Time.Archived > 0 {
				continue
			}
			out = append(out, Session{
				ID: session.ID, ParentID: session.ParentID,
				Directory: session.Location.Directory, Updated: session.Time.Updated,
			})
		}
		if page.Cursor.Next == "" {
			return out, nil
		}
		if _, ok := seen[page.Cursor.Next]; ok {
			return nil, fmt.Errorf("OpenCode session pagination repeated cursor")
		}
		seen[page.Cursor.Next] = struct{}{}
		cursor = page.Cursor.Next
	}
}

// GetSession reads one exact session by ID.
func (c *Client) GetSession(ctx context.Context, id string) (Session, error) {
	if c.SessionID == "" {
		c.SessionID = id
	}
	if c.Version != APIV1 && c.Version != APIV2 {
		return Session{}, fmt.Errorf("OpenCode API version is not set")
	}
	rawID := id
	id = url.PathEscape(id)
	if c.Version == APIV1 {
		var session struct {
			ID        string `json:"id"`
			ParentID  string `json:"parentID"`
			Directory string `json:"directory"`
			Time      struct {
				Updated  int64 `json:"updated"`
				Archived int64 `json:"archived"`
			} `json:"time"`
		}
		if err := c.getJSON(ctx, c.endpoint("/session/"+id), &session); err != nil {
			return Session{}, err
		}
		return Session{ID: session.ID, ParentID: session.ParentID, Directory: session.Directory, Updated: session.Time.Updated, Archived: session.Time.Archived > 0}, nil
	}
	var response struct {
		Data struct {
			ID       string `json:"id"`
			ParentID string `json:"parentID"`
			Time     struct {
				Updated  int64 `json:"updated"`
				Archived int64 `json:"archived"`
			} `json:"time"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, c.endpoint("/api/session/"+id), &response); err != nil {
		return Session{}, err
	}
	if response.Data.ID == "" || response.Data.ID != rawID || response.Data.ParentID != "" || response.Data.Time.Archived > 0 {
		return Session{}, fmt.Errorf("OpenCode session %s is missing, archived, or a child session", id)
	}
	return Session{
		ID: response.Data.ID, ParentID: response.Data.ParentID,
		Directory: response.Data.Location.Directory, Updated: response.Data.Time.Updated,
	}, nil
}

func (c *Client) endpoint(path string) string {
	return strings.TrimRight(c.BaseURL, "/") + path
}

func (c *Client) getJSON(ctx context.Context, endpoint string, dst any) error {
	path := strings.TrimPrefix(endpoint, strings.TrimRight(c.BaseURL, "/"))
	err := c.getJSONOnce(ctx, endpoint, dst)
	if err == nil || ctx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var failure *requestFailure
	if !errors.As(err, &failure) {
		return err
	}
	changed, refreshErr := c.refreshChanged(ctx)
	if refreshErr != nil {
		return refreshErr
	}
	if !changed {
		return err
	}
	return c.getJSONOnce(ctx, c.endpoint(path), dst)
}

type requestFailure struct{ err error }

const maxJSONResponseBytes = 64 * 1024 * 1024

func decodeLimitedJSON(r io.Reader, limit int64, dst any) error {
	lr := &io.LimitedReader{R: r, N: limit + 1}
	err := json.NewDecoder(lr).Decode(dst)
	if lr.N == 0 {
		return fmt.Errorf("response exceeded %d-byte limit", limit)
	}
	if err != nil {
		return err
	}
	return nil
}

func (e *requestFailure) Error() string { return e.err.Error() }
func (e *requestFailure) Unwrap() error { return e.err }

func (c *Client) getJSONOnce(ctx context.Context, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.username(), c.Password)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return &requestFailure{fmt.Errorf("OpenCode GET %s: %w", endpoint, err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			return &requestFailure{fmt.Errorf("OpenCode GET: HTTP 401")}
		}
		return fmt.Errorf("OpenCode GET %s: HTTP %d", endpoint, resp.StatusCode)
	}
	if err := decodeLimitedJSON(resp.Body, maxJSONResponseBytes, dst); err != nil {
		return fmt.Errorf("decode OpenCode GET %s: %w", endpoint, err)
	}
	return nil
}

func get(ctx context.Context, client *http.Client, endpoint, username, password string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	if username != "" || password != "" {
		req.SetBasicAuth(username, password)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("OpenCode API probe: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, nil, fmt.Errorf("read OpenCode API probe: %w", err)
	}
	return resp.StatusCode, body, nil
}
