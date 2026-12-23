package occlient

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// MessageID scopes an idempotency key to one endpoint submission.
func MessageID(session, endpoint, event string) string {
	sum := sha256.Sum256([]byte(session + "\x00" + endpoint + "\x00" + event))
	return "msg_" + hex.EncodeToString(sum[:16])
}

func (c *Client) QueuePrompt(ctx context.Context, session, endpoint, event, text string) (string, error) {
	if c.SessionID == "" {
		c.SessionID = session
	}
	id := MessageID(session, endpoint, event)
	var result struct {
		Data struct{ ID, SessionID, Type string }
	}
	err := c.postIdempotent(ctx, "/api/session/"+url.PathEscape(session)+"/prompt", map[string]any{"id": id, "text": text, "delivery": "queue"}, &result)
	if err != nil {
		return "", err
	}
	if result.Data.ID != id || result.Data.SessionID != session || result.Data.Type != "user" {
		return "", fmt.Errorf("OpenCode V2 returned an unexpected queued prompt identity")
	}
	return id, nil
}

func (c *Client) QueueNotice(ctx context.Context, session, endpoint, text string) error {
	if c.SessionID == "" {
		c.SessionID = session
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return fmt.Errorf("generate notice ID: %w", err)
	}
	id := "msg_" + hex.EncodeToString(random[:])
	return c.postIdempotent(ctx, "/api/session/"+url.PathEscape(session)+"/synthetic", map[string]any{"id": id, "text": text, "description": "jkp delivery notice", "delivery": "queue", "resume": true}, nil)
}

func (c *Client) postIdempotent(ctx context.Context, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(path), bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.Username != "" || c.Password != "" {
			req.SetBasicAuth(c.username(), c.Password)
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt == 0 {
				if refreshErr := c.refresh(ctx); refreshErr != nil {
					return refreshErr
				}
				continue
			}
			return err
		}
		if resp.StatusCode == 401 && attempt == 0 {
			resp.Body.Close()
			changed, e := c.refreshChanged(ctx)
			if e != nil {
				return e
			}
			if changed {
				continue
			}
			return fmt.Errorf("OpenCode POST: HTTP 401")
		}
		if resp.StatusCode >= 300 {
			resp.Body.Close()
			return fmt.Errorf("OpenCode POST: HTTP %d", resp.StatusCode)
		}
		if out != nil {
			err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
		}
		resp.Body.Close()
		if err != nil && attempt == 0 {
			if e := c.refresh(ctx); e != nil {
				return e
			}
			continue
		}
		return err
	}
	return fmt.Errorf("OpenCode POST retry exhausted")
}
