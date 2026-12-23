package occlient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const v2MessagePageLimit = "10"

type v2Message struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Finish  string          `json:"finish"`
	Outcome string          `json:"outcome"`
	Error   json.RawMessage `json:"error"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}
type v2MessagePage struct {
	Data   []v2Message `json:"data"`
	Cursor struct {
		Next string `json:"next"`
	} `json:"cursor"`
}

// AwaitV2Reply accepts only a final assistant answer bounded by the exact
// submitted input and its successful idle. Additional steering fails closed.
func (c *Client) AwaitV2Reply(ctx context.Context, session, input string, interval time.Duration) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		messages, err := c.transcriptThrough(ctx, session, input)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", err
		}
		text, done, err := replyForInput(messages, input)
		if err != nil || done {
			return text, err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) transcriptThrough(ctx context.Context, session, input string) ([]v2Message, error) {
	path := "/api/session/" + url.PathEscape(session)
	var inbox struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, c.endpoint(path+"/inbox"), &inbox); err != nil {
		return nil, err
	}
	for _, item := range inbox.Data {
		if item.ID == input {
			return nil, nil
		}
	}
	var messages []v2Message
	cursor := ""
	seen := map[string]bool{}
	for {
		query := url.Values{}
		if cursor == "" {
			query.Set("order", "desc")
			query.Set("limit", v2MessagePageLimit)
		} else {
			query.Set("cursor", cursor)
		}
		var page v2MessagePage
		if err := c.getJSON(ctx, c.endpoint(path+"/message?"+query.Encode()), &page); err != nil {
			return nil, err
		}
		messages = append(messages, page.Data...)
		for _, m := range page.Data {
			if m.ID == input {
				return messages, nil
			}
		}
		cursor = page.Cursor.Next
		if cursor == "" {
			return nil, nil
		}
		if seen[cursor] {
			return nil, fmt.Errorf("OpenCode V2 message pagination repeated cursor")
		}
		seen[cursor] = true
	}
}

func replyForInput(messages []v2Message, input string) (string, bool, error) {
	found := false
	final := ""
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if !found {
			found = m.ID == input && m.Type == "user"
			continue
		}
		switch m.Type {
		case "user", "synthetic":
			return "", false, fmt.Errorf("OpenCode V2 reply attribution became ambiguous before completion")
		case "assistant":
			raw := bytes.TrimSpace(m.Error)
			if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
				return "", false, fmt.Errorf("OpenCode V2 assistant returned an error")
			}
			if m.Finish == "" || m.Finish == "tool-calls" {
				continue
			}
			var parts []string
			for _, p := range m.Content {
				if p.Type == "text" && p.Text != "" {
					parts = append(parts, p.Text)
				}
			}
			final = strings.TrimSpace(strings.Join(parts, "\n"))
		case "idle":
			if m.Outcome != "succeeded" {
				return "", false, fmt.Errorf("OpenCode V2 turn ended with outcome %q", m.Outcome)
			}
			if final == "" {
				return "", false, fmt.Errorf("OpenCode V2 turn completed without assistant text")
			}
			return final, true, nil
		}
	}
	return "", false, nil
}
